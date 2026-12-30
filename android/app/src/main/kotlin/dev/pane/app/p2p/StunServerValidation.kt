package dev.pane.app.p2p

import java.net.InetAddress
import java.net.UnknownHostException

/** Never resolve names from ICE stats or an untrusted STUN configuration while parsing. */
internal fun numericAddress(host: String?): InetAddress? {
    if (host.isNullOrEmpty() || host.length > 45) return null
    if (':' in host) {
        if (!host.all { it in "0123456789abcdefABCDEF:." }) return null
        return try { InetAddress.getByName(host) } catch (_: UnknownHostException) { null }
    }
    val parts = host.split('.')
    if (parts.size != 4) return null
    val bytes = ByteArray(4)
    for ((i, part) in parts.withIndex()) {
        val octet = part.toIntOrNull() ?: return null
        if (octet !in 0..255 || octet.toString() != part) return null
        bytes[i] = octet.toByte()
    }
    return InetAddress.getByAddress(bytes)
}

internal object StunServerValidation {
    private val label = Regex("[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?")

    fun uris(servers: List<String>): List<String> {
        require(servers.size <= 4)
        return servers.map { server ->
            val address = server.removePrefix("stun:")
            require(':' in address)
            val port = address.substringAfterLast(':')
            require(port.all { it in '0'..'9' } && port.toIntOrNull() in 1..65535)
            val raw = address.substringBeforeLast(':')
            val host = raw.removeSurrounding("[", "]")
            if (':' in host || host.all { it in "0123456789." }) {
                require(raw == if (':' in host) "[$host]" else host)
                val ip = requireNotNull(numericAddress(host))
                require(!ip.isAnyLocalAddress && !ip.isMulticastAddress)
            } else {
                require(host == raw && host.length <= 253 && host.split('.').all(label::matches))
                require(host.lowercase() !in setOf("turn", "turns", "stuns", "stun"))
            }
            "stun:$address"
        }
    }
}
