package dev.pane.app

import dev.pane.app.lan.DiscoveryHint
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.PANE_NSD
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode.*
import org.junit.Assert.*
import org.junit.Test
import java.net.InetAddress

class RemoteTargetTest {
    @Test fun numericAndDnsTargetsAreClassifiedWithoutChangingLanParsing() {
        for ((text, mode) in listOf(
            "[240e:12::c]:44771" to WAN_IPV6, "8.8.8.8:443" to WAN_IPV4,
            "100.63.255.255:1" to WAN_IPV4, "100.64.0.1:44771" to OVERLAY,
            "100.127.255.255:65535" to OVERLAY, "100.128.0.0:8" to WAN_IPV4,
            "[fd7a:115c:a1e0::1]:44771" to OVERLAY, "[fd7a:115c:a1e1::1]:44771" to LAN,
            "[fe80::12]:1" to LAN, "[fc00::2]:2" to LAN, "169.254.1.2:3" to LAN,
            "10.0.0.1:4" to LAN, "172.16.1.2:5" to LAN, "192.168.1.3:6" to LAN,
            "home.ddns.net:44771" to WAN_IPV4
        )) {
            val target = RemoteTarget.parse(text)
            assertEquals(text, mode, target.mode)
            assertEquals(text, target.authority())
            assertEquals(text.substringAfterLast(':').toInt(), target.port)
            if (mode != LAN)
                assertThrows(IllegalArgumentException::class.java) { Endpoint.parse(text) }
        }
        assertNull(RemoteTarget.parse("home.example.com:80").address)
        assertEquals(OVERLAY, RemoteTarget.parse("10.0.0.8:1", OVERLAY).mode)
        assertThrows(IllegalArgumentException::class.java) { RemoteTarget.parse("10.0.0.8:1", WAN_IPV4) }
        assertThrows(IllegalArgumentException::class.java) { RemoteTarget.parse("[fe80::2]:1", OVERLAY) }
        assertThrows(IllegalArgumentException::class.java) { RemoteTarget.parse("8.8.8.8:80", LAN) }
    }

    @Test fun tailscaleUlaIsOverlayOnlyWhileOrdinaryUlasRemainLanHints() {
        val txt = mapOf("v" to "1", "id" to "pc", "fp" to "0123456789abcdef",
            "pair" to "44772", "mtls" to "44771").mapValues { it.value.toByteArray() }
        fun discover(ip: String) = DiscoveryHint.parse(PANE_NSD, InetAddress.getByName(ip), 44771, txt)
        for (ip in listOf("fd7a:115c:a1e0::2", "fd7a:115c:a1e0:ffff::1")) {
            val text = "[$ip]:44772"
            assertEquals(OVERLAY, RemoteTarget.parse(text).mode)
            assertThrows(IllegalArgumentException::class.java) { Endpoint.parse(text) }
            assertThrows(IllegalArgumentException::class.java) { discover(ip) }
        }
        for (ip in listOf("fd12::2", "fd7a:115c:a1e1::2")) {
            assertEquals(Endpoint.parse("[$ip]:44772"), discover(ip).pairing)
        }
    }

    @Test fun rejectsUnsafeAddressesSchemesAndAmbiguousAuthorities() {
        for (text in listOf("127.44.3.2:9", "[::1]:9", "0.0.0.0:9", "[::]:9", "224.0.0.1:9",
            "[ff02::1]:9", "255.255.255.255:9", "1.2.3.256:9", "127.1:9", "001.2.3.4:80",
            "[::ffff:7f00:1]:9", "[1::2::3]:4", "[fd00::1%wlan0]:9", "240e::2:9",
            "http://home.example.com:9", "example.org/path:9", "host.com:9/", "host.com :8", " example.com:9",
            "host.com:9 ", "a@host.com:80", "bad-.com:9", "bad..org:9", "bad_host.com:9", "mdns.local:443",
            "", ":1", "home.ddns.net", "host.com:", "a.com:0", "a.com:65536", "a.com:-5", "a.com:+42")) {
            assertThrows(text, IllegalArgumentException::class.java) { RemoteTarget.parse(text) }
        }
    }

    @Test fun ddnsCannotBypassTheLanAndOverlayGuards() {
        val target = RemoteTarget.parse("home.ddns.net:44771")
        for (ip in listOf("::1", "127.0.0.1", "10.0.0.1", "192.168.0.10", "169.254.1.2",
            "fd00::1", "fe80::2", "100.64.2.1", "fd7a:115c:a1e0::1", "ff02::1")) {
            assertFalse(ip, target.accepts(InetAddress.getByName(ip)))
        }
        assertTrue(target.accepts(InetAddress.getByName("240e::1")))
        assertTrue(target.accepts(InetAddress.getByName("8.8.8.8")))
    }
}
