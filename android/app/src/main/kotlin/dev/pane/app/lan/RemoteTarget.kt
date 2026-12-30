package dev.pane.app.lan

import dev.pane.app.protocol.hex
import java.net.Inet4Address
import java.net.Inet6Address
import java.net.InetAddress
import java.net.UnknownHostException

enum class TransportPathMode(val wire: String) {
    LAN("lan"), WAN_IPV6("ipv6_direct"), WAN_IPV4("ipv4_direct"), OVERLAY("overlay_direct"), P2P_DIRECT("p2p_direct");

    companion object {
        // A P2P route is established locally. Never trust an advertised endpoint or label for it.
        fun fromWire(value: String?) = entries.firstOrNull { it != P2P_DIRECT && it.wire == value }
    }
}

/** A business listener only. Parsing never resolves a name or grants access to a LAN socket. */
class RemoteTarget private constructor(
    val host: String, val port: Int, val mode: TransportPathMode, val address: InetAddress?
) {
    fun authority() = if (address is Inet6Address) "[$host]:$port" else "$host:$port"
    internal fun canonicalKey(): Pair<String, Int> = (address?.address?.hex() ?: host.lowercase()) to port
    internal fun endpoint() = Endpoint(checkNotNull(address), port)

    // A DDNS answer must never turn a WAN permit into access to a local or mesh service.
    internal fun accepts(ip: InetAddress): Boolean = if (address != null) address == ip
        else when (classify(ip)) {
            TransportPathMode.WAN_IPV6, TransportPathMode.WAN_IPV4 -> true
            else -> false
        }

    companion object {
        private val label = Regex("[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?")
        private val octet = Regex("0|[1-9][0-9]{0,2}")

        internal fun lan(peer: Endpoint) = RemoteTarget(checkNotNull(peer.address.hostAddress),
            peer.port, TransportPathMode.LAN, peer.address)

        internal fun p2p(peer: Endpoint) = RemoteTarget(checkNotNull(peer.address.hostAddress),
            peer.port, TransportPathMode.P2P_DIRECT, peer.address)

        private fun classify(ip: InetAddress): TransportPathMode? {
            if (ip.isAnyLocalAddress || ip.isMulticastAddress || ip.isLoopbackAddress) return null
            val bytes = ip.address
            val first = bytes[0].toInt() and 255
            return when {
                ip.isTailscaleV6() -> TransportPathMode.OVERLAY
                ip.isLanHint() -> TransportPathMode.LAN
                ip is Inet6Address -> if (first in 0x20..0x3f) TransportPathMode.WAN_IPV6 else null
                first == 100 && (bytes[1].toInt() and 255) in 64..127 -> TransportPathMode.OVERLAY
                ip is Inet4Address && first in 1..223 -> TransportPathMode.WAN_IPV4
                else -> null
            }
        }

        fun parse(text: String, explicitMode: TransportPathMode? = null): RemoteTarget {
            require(text.length in 3..259 && ':' in text)
            val port = parsePort(text.substringAfterLast(':'))
            val raw = text.substringBeforeLast(':')
            val ip = when {
                raw.startsWith('[') && raw.endsWith(']') -> {
                    val v6 = raw.drop(1).dropLast(1)
                    require(':' in v6 && v6.matches(Regex("[0-9a-fA-F:]+")))
                    try {
                        InetAddress.getByName(v6).also { require(it is Inet6Address) }
                    } catch (e: UnknownHostException) { throw IllegalArgumentException(e) }
                }
                raw.all { it in '0'..'9' || it == '.' } -> {
                    val parts = raw.split('.')
                    require(parts.size == 4)
                    InetAddress.getByAddress(parts.map {
                        require(octet.matches(it) && it.toInt() <= 255)
                        it.toInt().toByte()
                    }.toByteArray())
                }
                else -> {
                    val labels = raw.split('.')
                    require(raw.length <= 253 && labels.size >= 2 && labels.all { label.matches(it) })
                    require(labels.last().any { it.isLetter() } &&
                        !raw.endsWith(".localhost", true) && !raw.endsWith(".local", true))
                    val mode = explicitMode ?: TransportPathMode.WAN_IPV4
                    require(mode == TransportPathMode.WAN_IPV4 || mode == TransportPathMode.WAN_IPV6)
                    return RemoteTarget(raw.lowercase(), port, mode, null)
                }
            }
            val inferred = requireNotNull(classify(ip))
            // WireGuard and ZeroTier can assign an ordinary private address. Only an
            // explicit overlay selection may use it outside the hardware LAN guard.
            require(explicitMode == null || explicitMode == inferred ||
                (explicitMode == TransportPathMode.OVERLAY && inferred == TransportPathMode.LAN && !ip.isLinkLocalAddress))
            return RemoteTarget(raw.removeSurrounding("[", "]"), port, explicitMode ?: inferred, ip)
        }
    }
}
