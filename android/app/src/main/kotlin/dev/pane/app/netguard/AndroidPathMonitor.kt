package dev.pane.app.netguard

import android.content.Context
import android.content.BroadcastReceiver
import android.content.Intent
import android.content.IntentFilter
import android.net.*
import android.net.NetworkCapabilities.*
import android.os.Build
import androidx.core.content.ContextCompat
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import java.io.Closeable
import java.net.Inet6Address
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.Socket
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicBoolean

internal data class AdapterInfo(
    val up: Boolean,
    val loopback: Boolean,
    val pointToPoint: Boolean,
    val addresses: List<InetAddress>
)

interface MonitoredPath : Closeable {
    val guard: DirectPathGuard
}

internal fun NetworkCapabilities.isHardwareLan() =
    (hasTransport(TRANSPORT_WIFI) || hasTransport(TRANSPORT_ETHERNET)) &&
        hasCapability(NET_CAPABILITY_NOT_VPN) && !hasTransport(TRANSPORT_VPN) && !hasTransport(TRANSPORT_CELLULAR)

internal fun NetworkCapabilities.supportsRemote(overlay: Boolean): Boolean {
    if (hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL)) return false
    if (hasTransport(TRANSPORT_VPN) || !hasCapability(NET_CAPABILITY_NOT_VPN)) return overlay
    return hasCapability(NET_CAPABILITY_INTERNET) &&
        (overlay || hasTransport(TRANSPORT_CELLULAR) || hasTransport(TRANSPORT_WIFI) || hasTransport(TRANSPORT_ETHERNET))
}

/** Observe both the default route and other networks, including VPNs and offline Wi-Fi. */
class AndroidPathMonitor internal constructor(
    private val context: Context, target: RemoteTarget, private val permission: LocalNetworkPermissionController,
    private val report: (DirectPathState) -> Unit = {},
    private val adapterLookup: (String) -> AdapterInfo? = defaultAdapterLookup,
    private val bindSocket: (Network, Socket) -> Unit = { net, socket -> net.bindSocket(socket) }
) : MonitoredPath {
    internal constructor(
        context: Context, peer: Endpoint, permission: LocalNetworkPermissionController,
        report: (DirectPathState) -> Unit = {}, adapterLookup: (String) -> AdapterInfo?,
        bindSocket: (Network, Socket) -> Unit = { net, socket -> net.bindSocket(socket) }
    ) : this(context, RemoteTarget.lan(peer), permission, report, adapterLookup, bindSocket)

    constructor(
        context: Context, peer: Endpoint, permission: LocalNetworkPermissionController,
        report: (DirectPathState) -> Unit = {}
    ) : this(context, RemoteTarget.lan(peer), permission, report)

    companion object {
        private val defaultAdapterLookup: (String) -> AdapterInfo? = { name ->
            NetworkInterface.getByName(name)?.let {
                AdapterInfo(it.isUp, it.isLoopback, it.isPointToPoint, it.inetAddresses.toList())
            }
        }
    }
    override val guard = DirectPathGuard(target, permission)
    private val lan = target.mode == TransportPathMode.LAN
    private val overlay = target.mode == TransportPathMode.OVERLAY
    private val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    private val executor = context.mainExecutor
    @Volatile private var closed = false
    private val blockedNetworks = ConcurrentHashMap.newKeySet<Network>()
    private val lostNetworks = ConcurrentHashMap.newKeySet<Network>()
    private val captiveNetworks = ConcurrentHashMap.newKeySet<Network>()
    private val scheduled = AtomicBoolean()
    private val proxyChange = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) = scheduleRecheck()
    }
    private inner class Changes : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            if (closed) return
            lostNetworks.remove(network)
            if (overlay) guard.activeHandle?.takeIf { it != network.networkHandle }?.let {
                if (guard.pause(it) != null) report(DirectPathState.PAUSED_NETWORK_CHANGE)
            }
            scheduleRecheck()
        }
        override fun onLost(network: Network) {
            if (closed) return
            // ConnectivityManager can still include a lost handle in the next snapshot.
            lostNetworks.add(network)
            blockedNetworks.remove(network)
            captiveNetworks.remove(network)
            pauseIfAffected(network)
            if (lan) permission.networkLost(network.networkHandle)
            scheduleRecheck()
        }
        override fun onLosing(network: Network, maxMsToLive: Int) = scheduleRecheck()
        override fun onUnavailable() = scheduleRecheck()
        override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) {
            if (closed) return
            // Even a transient change must retire requests before a later callback
            // can restore the original evidence and coalesce with this recheck.
            if (lan && network.networkHandle == guard.activeHandle) {
                val link = try { properties.fingerprint() } catch (_: RuntimeException) { null }
                pauseIfAffected(network) { it.link != link }
            }
            scheduleRecheck()
        }
        override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
            if (closed) return
            if (!lan) {
                if (capabilities.hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL)) {
                    captiveNetworks.add(network)
                    val risk = DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK
                    if (guard.pause(network.networkHandle, reason = risk) != null) report(risk)
                } else {
                    captiveNetworks.remove(network)
                    if (!capabilities.supportsRemote(overlay)) pauseIfAffected(network)
                }
            } else if (!capabilities.isHardwareLan() || capabilities.hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL)) {
                pauseIfAffected(network) { true }
            }
            scheduleRecheck()
        }
        override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
            if (closed) return
            if (blocked) {
                blockedNetworks.add(network)
                pauseIfAffected(network)
            } else blockedNetworks.remove(network)
            scheduleRecheck()
        }
    }

    private val default = Changes()
    private val all = Changes()
    private val subscription = if (!lan) null else permission.observe {
        // The guard's own synchronous observer already revoked the path.
        if (!closed) report(guard.state)
        scheduleRecheck()
    }

    init {
        try {
            manager.registerDefaultNetworkCallback(default)
            if (lan) {
                ContextCompat.registerReceiver(context, proxyChange,
                    IntentFilter(android.net.Proxy.PROXY_CHANGE_ACTION), ContextCompat.RECEIVER_NOT_EXPORTED)
            }
            if (!overlay) {
                val request = NetworkRequest.Builder()
                if (Build.VERSION.SDK_INT >= 30) request.clearCapabilities()
                else request.removeCapability(NET_CAPABILITY_NOT_VPN)
                    .removeCapability(NET_CAPABILITY_TRUSTED).removeCapability(NET_CAPABILITY_NOT_RESTRICTED)
                manager.registerNetworkCallback(request.build(), all)
            }
            recheck()
        } catch (_: RuntimeException) { close() }
    }

    private fun pauseIfAffected(network: Network, invalidates: ((VerifiedPath) -> Boolean)? = null) {
        if (guard.pause(network.networkHandle, invalidates) != null) report(DirectPathState.PAUSED_NETWORK_CHANGE)
    }

    private fun LinkProperties.fingerprint(): LinkFingerprint {
        val prefixes = linkAddresses.mapTo(mutableSetOf()) { Prefix(it.address, it.prefixLength) }
        val paths = routes.mapTo(mutableSetOf()) { route ->
            val destination = route.destination
            val type = if (Build.VERSION.SDK_INT >= 33) route.type else null
            val direct = route.getInterface() == interfaceName &&
                route.gateway?.isAnyLocalAddress != false &&
                (Build.VERSION.SDK_INT < 33 || type == RouteInfo.RTN_UNICAST)
            Route(Prefix(destination.address, destination.prefixLength), direct, route.gateway, route.getInterface(), type)
        }
        return LinkFingerprint(interfaceName, prefixes, paths)
    }

    // The two callbacks often deliver the same burst. Read a fresh snapshot off the
    // callback thread, allowing events during collection to request another pass.
    private fun scheduleRecheck() {
        if (closed || !scheduled.compareAndSet(false, true)) return
        executor.execute {
            scheduled.set(false)
            if (!closed) recheck()
        }
    }

    fun recheck() {
        guard.reevaluate(report) { if (lan) collect() else collectRemote() }
    }

    private fun Network.hasGlobalIpv6(): Boolean {
        val props = manager.getLinkProperties(this) ?: return false
        return props.linkAddresses.any { linkAddr ->
            val addr = linkAddr.address
            addr is Inet6Address && !addr.isLoopbackAddress && !addr.isLinkLocalAddress &&
                !addr.isAnyLocalAddress && !addr.isMulticastAddress &&
                (addr.address[0].toInt() and 0xff) in 0x20..0x3f
        }
    }

    private fun remoteEvidence(
        network: Network,
        caps: NetworkCapabilities,
        bind: Boolean,
        forceRedirect: Boolean = false
    ): Evidence = Evidence(
        networkHandle = network.networkHandle,
        internet = caps.hasCapability(NET_CAPABILITY_INTERNET),
        wifi = caps.hasTransport(TRANSPORT_WIFI),
        ethernet = caps.hasTransport(TRANSPORT_ETHERNET),
        cellular = caps.hasTransport(TRANSPORT_CELLULAR),
        vpn = caps.hasTransport(TRANSPORT_VPN) || !caps.hasCapability(NET_CAPABILITY_NOT_VPN),
        redirect = forceRedirect || network in captiveNetworks || caps.hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL),
        // Leave mesh routing to the OS. A physical binding bypasses unrelated VPN/proxy apps for direct WAN.
        bindNetwork = if (!bind) null else { socket -> bindSocket(network, socket) },
        resolve = { name -> network.getAllByName(name).toList() }
    )

    @Suppress("DEPRECATION")
    private fun collectRemote(): Evidence {
        val active = manager.activeNetwork
        if (overlay) {
            val network = active ?: return Evidence(online = false)
            val caps = manager.getNetworkCapabilities(network) ?: return Evidence(online = false)
            if (network in lostNetworks || network in blockedNetworks || network != manager.activeNetwork)
                return Evidence(online = false)
            return remoteEvidence(network, caps, bind = false)
        }
        val candidates = buildList {
            if (active != null) add(active)
            addAll(manager.allNetworks)
        }.distinct().filter { it !in lostNetworks && it !in blockedNetworks }
        if (candidates.isEmpty()) return Evidence(online = false)
        val snapshots = candidates.mapNotNull { net ->
            manager.getNetworkCapabilities(net)?.let { net to it }
        }
        if (snapshots.isEmpty()) return Evidence(online = false)

        val eligible = snapshots.filter { (net, caps) ->
            net !in captiveNetworks && caps.supportsRemote(false)
        }
        val currentHandle = guard.activeHandle
        val wantIpv6 = guard.mode == TransportPathMode.WAN_IPV6
        // Rank all eligible physical links together so IPv4-only default Wi-Fi does not shadow
        // a validated global-IPv6 cellular link, while preserving a still-suitable active binding.
        val chosen = eligible.maxWithOrNull(compareBy<Pair<Network, NetworkCapabilities>>(
            { (net, _) -> if (wantIpv6 && net.hasGlobalIpv6()) 1 else 0 },
            { (_, caps) -> if (caps.hasCapability(NET_CAPABILITY_VALIDATED)) 1 else 0 },
            { (net, _) -> if (currentHandle != null && net.networkHandle == currentHandle) 1 else 0 },
            { (net, _) -> if (active != null && net == active) 1 else 0 },
            { (_, caps) ->
                when {
                    caps.hasTransport(TRANSPORT_ETHERNET) -> 3
                    caps.hasTransport(TRANSPORT_WIFI) -> 2
                    caps.hasTransport(TRANSPORT_CELLULAR) -> 1
                    else -> 0
                }
            }
        ))

        if (chosen != null) {
            val (net, caps) = chosen
            if (net in lostNetworks || net in blockedNetworks) return Evidence(online = false)
            return remoteEvidence(net, caps, bind = true)
        }

        val captivePhysical = snapshots.firstOrNull { (net, caps) ->
            (net in captiveNetworks || caps.hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL)) &&
                !caps.hasTransport(TRANSPORT_VPN) && caps.hasCapability(NET_CAPABILITY_NOT_VPN) &&
                (caps.hasTransport(TRANSPORT_CELLULAR) || caps.hasTransport(TRANSPORT_WIFI) || caps.hasTransport(TRANSPORT_ETHERNET))
        }
        if (captivePhysical != null) {
            return remoteEvidence(captivePhysical.first, captivePhysical.second, bind = true, forceRedirect = true)
        }

        val activeSnapshot = active?.let { net -> snapshots.firstOrNull { it.first == net } }
        val fallback = activeSnapshot ?: snapshots.firstOrNull { (_, caps) ->
            caps.hasCapability(NET_CAPABILITY_INTERNET) || caps.hasTransport(TRANSPORT_VPN)
        } ?: return Evidence(online = false)
        return remoteEvidence(fallback.first, fallback.second, bind = false)
    }

    @Suppress("DEPRECATION")
    private fun collect(): Evidence {
        val networks = manager.allNetworks.toList()
        if (networks.isEmpty()) return Evidence(online = false)
        val snapshots = networks.mapNotNull { network ->
            if (network in blockedNetworks || network in lostNetworks) return@mapNotNull null
            val caps = manager.getNetworkCapabilities(network) ?: return@mapNotNull null
            val links = manager.getLinkProperties(network) ?: return@mapNotNull null
            network to (caps to links)
        }.toMap()
        if (snapshots.isEmpty()) return Evidence(online = false)
        // Find a real non-VPN Wi-Fi/Ethernet network that owns a direct on-link route
        // to the numeric LAN peer. Binding sockets directly to that hardware Network
        // bypasses system HTTP proxies and unrelated VPNs (e.g. Clash/Shadowrocket)
        // so LAN traffic stays direct without forcing the user to turn off their proxy.
        val remote = guard.peer.address
        val hardware = snapshots.entries.filter { (_, pair) -> pair.first.isHardwareLan() }
        val matchingLan = hardware.filter { (_, pair) ->
            pair.second.linkAddresses.any { Prefix(it.address, it.prefixLength).matches(remote) }
        }
        // Prefer the current binding when Android reorders otherwise eligible networks.
        val active = guard.activeHandle
        val candidate = matchingLan.firstOrNull { (net, _) -> net.networkHandle == active }
            ?: matchingLan.firstOrNull { (net, _) -> permission.grantForPath(guard.peer, net.networkHandle) != null }
            ?: matchingLan.firstOrNull()
            ?: hardware.firstOrNull { (net, _) -> net == manager.activeNetwork }
            ?: return Evidence()
        val (lanNet, pair) = candidate
        val (caps, link) = pair
        val name = link.interfaceName ?: return Evidence()
        val adapter = adapterLookup(name) ?: return Evidence()
        if (!adapter.up || adapter.loopback || adapter.pointToPoint) return Evidence()
        val fingerprint = link.fingerprint()
        // Cellular/IMS/VPN membership may change while reading a perfectly stable LAN.
        if (lanNet !in manager.allNetworks || lanNet in blockedNetworks || lanNet in lostNetworks) return Evidence()
        return Evidence(
            lanInterface = name.isNotBlank(),
            interfaceName = name,
            wifi = caps.hasTransport(TRANSPORT_WIFI),
            ethernet = caps.hasTransport(TRANSPORT_ETHERNET),
            local = fingerprint.prefixes.filter { it.address in adapter.addresses },
            advertisedPrefixes = fingerprint.prefixes,
            routes = fingerprint.routes.toList(),
            networkHandle = lanNet.networkHandle,
            // DirectClient connects to numeric LAN IPs with Proxy.NO_PROXY and binds
            // sockets directly to lanNet, so neither browser HTTP proxies, Private DNS,
            // nor an unrelated internet VPN can intercept the bound hardware Wi-Fi flow.
            proxy = false,
            vpn = false,
            redirect = caps.hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL),
            bindNetwork = { socket -> bindSocket(lanNet, socket) }
        )
    }

    override fun close() {
        closed = true
        subscription?.close()
        guard.close()
        runCatching { manager.unregisterNetworkCallback(default) }
        if (lan) {
            runCatching { context.unregisterReceiver(proxyChange) }
        }
        if (!overlay) {
            runCatching { manager.unregisterNetworkCallback(all) }
        }
    }
}
