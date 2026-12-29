package dev.pane.app.lan

import dev.pane.app.protocol.deviceIdFormat
import java.net.Inet6Address
import java.net.InetAddress
import java.util.concurrent.CopyOnWriteArraySet

data class Endpoint(val address: InetAddress, val port: Int) {
    init {
        require(port in 1..65535)
        require(!address.isAnyLocalAddress && !address.isMulticastAddress)
    }

    fun authority(): String {
        val host = checkNotNull(address.hostAddress)
        return if (address is Inet6Address) "[$host]:$port" else "$host:$port"
    }

    companion object {
        fun parse(text: String): Endpoint {
            val port = parsePort(text.substringAfterLast(':'))
            val host = text.substringBeforeLast(':')
            val ip = if (host.startsWith('[') && host.endsWith(']')) {
                val v6 = host.drop(1).dropLast(1)
                require(':' in v6 && v6.matches(Regex("[0-9a-fA-F:]+")))
                InetAddress.getByName(v6).also { require(it is Inet6Address) }
            } else {
                val octets = host.split('.')
                require(octets.size == 4)
                InetAddress.getByAddress(octets.map {
                    require(it.matches(Regex("0|[1-9][0-9]{0,2}")) && it.toInt() <= 255)
                    it.toInt().toByte()
                }.toByteArray())
            }
            require(ip.isLanHint())
            return Endpoint(ip, port)
        }
    }
}

/** Only user-entered business addresses may omit the port. Pairing and wire hints stay strict. */
internal fun parseLanAddress(text: String): Endpoint? {
    val input = text.trim()
    val authority = when {
        ':' !in input || input.endsWith(']') -> "$input:44771"
        !input.startsWith('[') && input.count { it == ':' } > 1 -> "[$input]:44771"
        else -> input
    }
    return runCatching { Endpoint.parse(authority) }.getOrNull()
}

// Tailscale reserves fd7a:115c:a1e0::/48 inside the otherwise LAN-eligible ULA range.
private val tailscalePrefix = byteArrayOf(0xfd.toByte(), 0x7a, 0x11, 0x5c, 0xa1.toByte(), 0xe0.toByte())

internal fun InetAddress.isTailscaleV6() = this is Inet6Address && address.let { bytes ->
    tailscalePrefix.indices.all { bytes[it] == tailscalePrefix[it] }
}

internal fun InetAddress.isLanHint() = !isLoopbackAddress && !isAnyLocalAddress && !isMulticastAddress && !isTailscaleV6() &&
    (isSiteLocalAddress || isLinkLocalAddress || (this is Inet6Address && address[0].toInt() and 0xfe == 0xfc))

internal fun parsePort(text: String): Int {
    require(text.matches(Regex("[1-9][0-9]{0,4}")))
    return text.toInt().also { require(it <= 65535) }
}

const val PANE_NSD = "_pane._tcp."

class DiscoveryHint private constructor(
    val id: String, val fingerprintPrefix: String, val pairing: Endpoint, val business: Endpoint
) {
    val grantsAuthorization = false

    companion object {
        fun parse(type: String, ip: InetAddress, port: Int, txt: Map<String, ByteArray>): DiscoveryHint {
            require(type.trim('.') in setOf("_pane._tcp", "_pane._tcp.local") && ip.isLanHint())
            fun field(key: String) = txt.getValue(key).decodeToString(throwOnInvalidSequence = true)
            require(field("v") == "1" && deviceIdFormat.matches(field("id")))
            require(field("fp").matches(Regex("[0-9a-f]{16}")))
            require(parsePort(field("mtls")) == port)
            return DiscoveryHint(field("id"), field("fp"), Endpoint(ip, parsePort(field("pair"))), Endpoint(ip, port))
        }
    }
}

enum class LanPermission(val guidance: String) {
    NOT_REQUIRED("Local network permission is not required on this Android version."),
    UNKNOWN("Check local network access."),
    PROMPT_REQUIRED("Allow local network access to find computers or enter an address."),
    GRANTED("Local network access allowed."),
    DENIED("Access denied. Retry, choose one computer, or open app permissions in Settings."),
    PERMANENTLY_DENIED("Open Settings and allow Nearby devices, or choose one computer."),
    REVOKED_AT_RUNTIME("Local network access was revoked. Connections stopped. Check Settings."),
    SYSTEM_PICKER_GRANTED("Only the selected service is available.")
}

enum class LanGrant(val header: String) { LEGACY("not_required"), BROAD("granted"), PICKER("system_picker") }

class LocalNetworkPermissionController(
    api: Int,
    private val hasPermission: () -> Boolean
) {
    private val legacy = api < 37
    private val listeners = CopyOnWriteArraySet<() -> Unit>()
    @Volatile var state = if (legacy) LanPermission.NOT_REQUIRED else LanPermission.UNKNOWN
        private set
    private data class Selection(val endpoints: Set<Endpoint>, val networkHandle: Long?)
    @Volatile private var selection: Selection? = null

    fun observe(listener: () -> Unit): AutoCloseable {
        listeners.add(listener)
        return AutoCloseable { listeners.remove(listener) }
    }

    @Synchronized private fun transition(next: LanPermission, scope: Selection? = null) {
        if (legacy || (state == next && scope == selection)) return
        selection = scope
        state = next
        listeners.forEach { it() }
    }

    @Synchronized fun refresh() {
        if (legacy) return
        if (hasPermission()) transition(LanPermission.GRANTED)
        else if (state == LanPermission.GRANTED) revoked()
        else if (state == LanPermission.UNKNOWN) transition(LanPermission.PROMPT_REQUIRED)
    }

    fun result(granted: Boolean, canAskAgain: Boolean) = transition(when {
        granted && hasPermission() -> LanPermission.GRANTED
        canAskAgain -> LanPermission.DENIED
        else -> LanPermission.PERMANENTLY_DENIED
    })

    internal fun picked(hint: DiscoveryHint, networkHandle: Long? = null) {
        if (!legacy && !hasPermission()) {
            transition(LanPermission.SYSTEM_PICKER_GRANTED, Selection(setOf(hint.business, hint.pairing), networkHandle))
        }
    }

    fun revoked() = transition(LanPermission.REVOKED_AT_RUNTIME)

    @Synchronized internal fun networkLost(handle: Long) {
        if (selection?.networkHandle == handle) revoked()
    }

    /** Endpoint lookup is sufficient for discovery. A socket also needs the selected network. */
    @Synchronized internal fun grantForPath(peer: Endpoint, networkHandle: Long?): LanGrant? {
        val grant = grant(peer)
        if (grant == LanGrant.PICKER && (networkHandle == null || networkHandle != selection?.networkHandle)) return null
        return grant
    }

    fun grant(peer: Endpoint? = null): LanGrant? {
        if (state == LanPermission.GRANTED && !hasPermission()) revoked()
        return when (state) {
            LanPermission.NOT_REQUIRED -> LanGrant.LEGACY
            LanPermission.GRANTED -> LanGrant.BROAD
            LanPermission.SYSTEM_PICKER_GRANTED -> if (peer != null && selection?.endpoints?.contains(peer) == true) LanGrant.PICKER else null
            else -> null
        }
    }

    fun manual(text: String): Endpoint {
        check(grant() != null) { state.guidance }
        return Endpoint.parse(text)
    }
}
