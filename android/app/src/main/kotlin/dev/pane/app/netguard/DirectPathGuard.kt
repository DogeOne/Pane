package dev.pane.app.netguard

import dev.pane.app.lan.*
import java.io.Closeable
import java.io.IOException
import java.net.InetAddress
import java.net.Socket
import java.util.concurrent.CopyOnWriteArraySet

enum class DirectPathState(val diagnostic: String) {
    VERIFIED_LAN("Direct LAN verified"),
    PAUSED_NETWORK_CHANGE("Network changed. Checking the path."),
    PAUSED_INSUFFICIENT_EVIDENCE("Direct route not verified. Check the network and device address."),
    PAUSED_PROXY_OR_REDIRECT_RISK("Proxy, tunnel or redirection risk. Check network settings."),
    PAUSED_LAN_PERMISSION_MISSING("Allow local network access or select a device."),
    OFFLINE("No active network.")
}

internal data class Prefix(val address: InetAddress, val bits: Int) {
    fun matches(other: InetAddress): Boolean {
        val a = address.address
        val b = other.address
        if (a.size != b.size || bits !in 1..a.size * 8) return false
        for (i in 0 until bits) {
            val mask = 128 shr (i % 8)
            if ((a[i / 8].toInt() xor b[i / 8].toInt()) and mask != 0) return false
        }
        return true
    }
}

internal data class Route(val prefix: Prefix, val onLink: Boolean)
internal data class Evidence(
    val online: Boolean = true,
    val lanInterface: Boolean = false,
    val local: List<Prefix> = emptyList(),
    val routes: List<Route> = emptyList(),
    val networkHandle: Long? = null,
    // null means no independent observation was possible.
    val proxy: Boolean? = null, val vpn: Boolean? = null, val redirect: Boolean? = null,
    val bindNetwork: ((Socket) -> Unit)? = null
)

internal class VerifiedPath(
    val peer: Endpoint, val local: InetAddress, val grant: LanGrant,
    val networkHandle: Long?, val bindNetwork: ((Socket) -> Unit)? = null
) {
    val evidence = "interfaces,routes,no-proxy,no-redirect"
}

/** Each verification is for exactly one peer and one network generation. */
class DirectPathGuard internal constructor(
    val peer: Endpoint,
    private val permission: LocalNetworkPermissionController,
    private val testLoopback: Boolean = false
) : Closeable {
    private val cancellations = CopyOnWriteArraySet<() -> Unit>()
    @Volatile var state = DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE
        private set
    @Volatile private var path: VerifiedPath? = null
    private var generation = 0L
    private var closed = false
    private val observer = permission.observe {
        val ticket = pause()
        finish(ticket, DirectPathState.PAUSED_LAN_PERMISSION_MISSING)
    }

    internal fun onPause(cancel: () -> Unit): AutoCloseable {
        cancellations.add(cancel)
        return AutoCloseable { cancellations.remove(cancel) }
    }

    internal fun pause(): Long {
        val ticket = synchronized(this) {
            state = DirectPathState.PAUSED_NETWORK_CHANGE
            path = null
            ++generation
        }
        cancellations.forEach { it() }
        return ticket
    }

    internal fun changed(collect: () -> Evidence) {
        val ticket = pause()
        val facts = try { collect() } catch (_: Exception) { Evidence() }
        evaluate(ticket, facts)
    }

    @Synchronized private fun finish(ticket: Long, next: DirectPathState, verified: VerifiedPath? = null) {
        if (!closed && ticket == generation) {
            path = verified
            state = next
        }
    }

    private fun evaluate(ticket: Long, facts: Evidence) {
        val grant = permission.grantForPath(peer, facts.networkHandle)
            ?: return finish(ticket, DirectPathState.PAUSED_LAN_PERMISSION_MISSING)
        if (!facts.online) return finish(ticket, DirectPathState.OFFLINE)
        val risks = listOf(facts.proxy, facts.vpn, facts.redirect)
        if (true in risks) return finish(ticket, DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK)
        val remote = peer.address
        val loopback = testLoopback && remote.isLoopbackAddress
        val matching = facts.routes.filter { it.prefix.matches(remote) }
        val source = facts.local.firstOrNull { local ->
            val ip = local.address
            !ip.isAnyLocalAddress && !ip.isMulticastAddress && ip.isLoopbackAddress == loopback &&
                (loopback || ip != remote) && local.matches(remote) &&
                matching.any { it.prefix.bits == local.bits && it.prefix.matches(ip) && it.onLink }
        }
        if (null in risks || !facts.lanInterface || (!loopback && !remote.isLanHint()) ||
            source == null || matching.any { !it.onLink }) {
            return finish(ticket, DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE)
        }
        finish(ticket, DirectPathState.VERIFIED_LAN, VerifiedPath(peer, source.address, grant, facts.networkHandle, facts.bindNetwork))
    }

    internal fun requirePath(expected: VerifiedPath? = null): VerifiedPath {
        val observed = path
        if (observed == null || (expected != null && expected !== observed) ||
            permission.grantForPath(peer, observed.networkHandle) != observed.grant ||
            state != DirectPathState.VERIFIED_LAN || observed !== path) {
            throw IOException("Direct LAN paused")
        }
        return observed
    }

    override fun close() {
        observer.close()
        synchronized(this) { closed = true }
        pause()
    }
}
