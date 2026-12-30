package dev.pane.app.netguard

import dev.pane.app.lan.*
import java.io.Closeable
import java.io.IOException
import java.net.InetAddress
import java.net.Socket
import java.util.concurrent.CopyOnWriteArraySet

enum class DirectPathState(val diagnostic: String) {
    VERIFIED_LAN("Direct LAN verified"),
    VERIFIED_WAN_IPV6("Direct IPv6 verified"),
    VERIFIED_WAN_IPV4("Direct IPv4 verified"),
    VERIFIED_OVERLAY("Direct overlay verified"),
    VERIFIED_P2P("Direct P2P verified"),
    PAUSED_NETWORK_CHANGE("Network changed. Checking the path."),
    PAUSED_INSUFFICIENT_EVIDENCE("Direct route not verified. Check the network and device address."),
    PAUSED_PROXY_OR_REDIRECT_RISK("Proxy, tunnel or redirection risk. Check network settings."),
    PAUSED_LAN_PERMISSION_MISSING("Allow local network access or select a device."),
    OFFLINE("No active network.");

    val isVerified get() = this == VERIFIED_LAN || this == VERIFIED_WAN_IPV6 ||
        this == VERIFIED_WAN_IPV4 || this == VERIFIED_OVERLAY || this == VERIFIED_P2P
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

internal data class Route(
    val prefix: Prefix, val onLink: Boolean, val gateway: InetAddress? = null,
    val interfaceName: String? = null, val type: Int? = null
)
internal data class LinkFingerprint(val interfaceName: String?, val prefixes: Set<Prefix>, val routes: Set<Route>)

internal data class Evidence(
    val online: Boolean = true,
    val lanInterface: Boolean = false,
    val local: List<Prefix> = emptyList(),
    val routes: List<Route> = emptyList(),
    val networkHandle: Long? = null,
    // null means no independent observation was possible.
    val proxy: Boolean? = null, val vpn: Boolean? = null, val redirect: Boolean? = null,
    val bindNetwork: ((Socket) -> Unit)? = null,
    val interfaceName: String? = null,
    val wifi: Boolean = false, val ethernet: Boolean = false,
    // Android may advertise more addresses than the independently checked adapter owns.
    val advertisedPrefixes: Set<Prefix>? = null,
    val internet: Boolean = false, val cellular: Boolean = false,
    val resolve: ((String) -> List<InetAddress>)? = null
)

// Constructed only after all three risk checks are explicitly false and the adapter
// is verified. Neither the closure's identity nor the order of Android lists is evidence.
private data class PathFingerprint(
    val handle: Long?, val link: LinkFingerprint, val wifi: Boolean, val ethernet: Boolean,
    val source: InetAddress?, val grant: LanGrant, val prefixes: Set<Prefix>,
    val bound: Boolean
)

internal class VerifiedPath(
    val mode: TransportPathMode, val local: InetAddress?, val grant: LanGrant, facts: Evidence
) {
    val networkHandle = facts.networkHandle
    val bindNetwork = facts.bindNetwork
    val resolve = facts.resolve
    val evidence = when (mode) {
        TransportPathMode.LAN -> "interfaces,routes,no-proxy,no-redirect"
        TransportPathMode.OVERLAY -> "overlay,no-captive-portal"
        else -> "wan,no-captive-portal"
    }
    val link = LinkFingerprint(facts.interfaceName, facts.advertisedPrefixes ?: facts.local.toSet(), facts.routes.toSet())
    private val fingerprint = PathFingerprint(networkHandle, link, facts.wifi, facts.ethernet,
        local, grant, facts.local.toSet(), bindNetwork != null)

    fun sameBinding(other: VerifiedPath?) = if (mode == TransportPathMode.LAN) fingerprint == other?.fingerprint
        else other != null && networkHandle == other.networkHandle
}

/** Each verification is for exactly one peer and one network generation. */
class DirectPathGuard internal constructor(
    internal val target: RemoteTarget,
    private val permission: LocalNetworkPermissionController,
    private val testLoopback: Boolean = false
) : Closeable {
    internal constructor(peer: Endpoint, permission: LocalNetworkPermissionController, testLoopback: Boolean = false) :
        this(RemoteTarget.lan(peer), permission, testLoopback)

    val mode get() = target.mode
    internal val peer get() = target.endpoint()
    internal fun accepts(ip: InetAddress) = target.accepts(ip) ||
        (testLoopback && target.address == null && ip.isLoopbackAddress)
    private val cancellations = CopyOnWriteArraySet<() -> Unit>()
    @Volatile var state = DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE
        private set
    @Volatile private var path: VerifiedPath? = null
    internal val activeHandle get() = path?.networkHandle
    private var generation = 0L
    private var inspection = 0L
    private var closed = false
    private val observer = if (mode != TransportPathMode.LAN) null else permission.observe {
        val ticket = pause()
        finish(ticket, DirectPathState.PAUSED_LAN_PERMISSION_MISSING)
    }

    internal fun onPause(cancel: () -> Unit): AutoCloseable {
        cancellations.add(cancel)
        return AutoCloseable { cancellations.remove(cancel) }
    }

    // Compare the handle and revoke under the same lock. Never run transport or
    // permission callbacks under it: they may close sockets or re-enter this guard.
    private fun beginPause(): Long {
        state = DirectPathState.PAUSED_NETWORK_CHANGE
        path = null
        return ++generation
    }

    internal fun pause(handle: Long? = null, invalidates: ((VerifiedPath) -> Boolean)? = null,
                       reason: DirectPathState = DirectPathState.PAUSED_NETWORK_CHANGE): Long? {
        val ticket = synchronized(this) {
            if (invalidates != null) {
                val verified = path ?: return null
                if (verified.networkHandle != handle || !invalidates(verified)) return null
            }
            // A disappearing alternate network may be the candidate of a pending
            // recheck. Discard that snapshot even when the current binding survives.
            ++inspection
            val active = activeHandle
            if (handle != null && active != null && handle != active) return null
            beginPause().also { state = reason }
        }
        cancellations.forEach { it() }
        return ticket
    }

    internal fun changed(collect: () -> Evidence) {
        val ticket = pause()
        val result = inspect(collect, null)
        finish(ticket, result.state, result.path)
    }

    /** Check the pinned route against fresh evidence before invalidating active requests. */
    internal fun reevaluate(report: (DirectPathState) -> Unit = {}, collect: () -> Evidence) {
        val (observed, previous) = synchronized(this) {
            if (closed) return
            ++inspection to path
        }
        val result = inspect(collect, previous?.local)
        val ticket = synchronized(this) {
            // A hard loss, permission callback or newer decision outranks this snapshot.
            if (closed || inspection != observed || path !== previous) return
            if (previous?.sameBinding(result.path) == true) return
            if (previous == null) ++generation else beginPause()
        }
        if (previous != null) {
            cancellations.forEach { it() }
            // A different valid route must also retire the UI's old session.
            if (result.path != null) report(DirectPathState.PAUSED_NETWORK_CHANGE)
        }
        if (finish(ticket, result.state, result.path)) report(result.state)
    }

    @Synchronized private fun finish(ticket: Long?, next: DirectPathState, verified: VerifiedPath? = null): Boolean {
        if (closed || ticket != generation) return false
        path = verified
        state = next
        return true
    }

    private data class Decision(val state: DirectPathState, val path: VerifiedPath? = null)

    private fun remoteDecision(facts: Evidence): Decision {
        if (!facts.online) return Decision(DirectPathState.OFFLINE)
        if (facts.redirect == true) return Decision(DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK)
        val overlay = mode == TransportPathMode.OVERLAY
        val physical = facts.internet && (facts.cellular || facts.wifi || facts.ethernet) && facts.vpn == false
        val eligible = if (overlay) facts.internet || facts.vpn == true else physical && facts.bindNetwork != null
        if (!eligible || facts.redirect != false || facts.networkHandle == null) {
            return Decision(DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE)
        }
        val verified = when (mode) {
            TransportPathMode.WAN_IPV6 -> DirectPathState.VERIFIED_WAN_IPV6
            TransportPathMode.WAN_IPV4 -> DirectPathState.VERIFIED_WAN_IPV4
            TransportPathMode.OVERLAY -> DirectPathState.VERIFIED_OVERLAY
            TransportPathMode.P2P_DIRECT -> DirectPathState.VERIFIED_P2P
            TransportPathMode.LAN -> error("LAN requires on-link evidence")
        }
        return Decision(verified, VerifiedPath(mode, null, LanGrant.LEGACY, facts))
    }

    private fun inspect(collect: () -> Evidence, preferred: InetAddress?): Decision {
        val facts = try { collect() } catch (_: Exception) { Evidence() }
        if (mode != TransportPathMode.LAN) return remoteDecision(facts)
        val grant = permission.grantForPath(peer, facts.networkHandle)
            ?: return Decision(DirectPathState.PAUSED_LAN_PERMISSION_MISSING)
        if (!facts.online) return Decision(DirectPathState.OFFLINE)
        val risks = listOf(facts.proxy, facts.vpn, facts.redirect)
        if (true in risks) return Decision(DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK)
        val remote = peer.address
        val loopback = testLoopback && remote.isLoopbackAddress
        val matching = facts.routes.filter { it.prefix.matches(remote) }
        val sources = facts.local.filter { local ->
            val ip = local.address
            !ip.isAnyLocalAddress && !ip.isMulticastAddress && ip.isLoopbackAddress == loopback &&
                (loopback || ip != remote) && local.matches(remote) &&
                matching.any { it.prefix.bits == local.bits && it.prefix.matches(ip) && it.onLink }
        }
        val source = sources.firstOrNull { it.address == preferred } ?: sources.firstOrNull()
        if (null in risks || !facts.lanInterface || (!loopback && !remote.isLanHint()) ||
            source == null || matching.any { !it.onLink }) {
            return Decision(DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE)
        }
        return Decision(DirectPathState.VERIFIED_LAN, VerifiedPath(mode, source.address, grant, facts))
    }

    internal fun requirePath(expected: VerifiedPath? = null): VerifiedPath {
        val observed = path
        if (observed == null || (expected != null && expected !== observed) ||
            (mode == TransportPathMode.LAN && permission.grantForPath(peer, observed.networkHandle) != observed.grant) ||
            !state.isVerified || observed !== path) {
            throw IOException("Direct path paused")
        }
        return observed
    }

    override fun close() {
        observer?.close()
        synchronized(this) { closed = true }
        pause()
    }
}
