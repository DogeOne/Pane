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
import java.io.Closeable
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.Socket
import java.util.concurrent.ConcurrentHashMap

internal data class AdapterInfo(
    val up: Boolean,
    val loopback: Boolean,
    val pointToPoint: Boolean,
    val addresses: List<InetAddress>
)

interface MonitoredPath : Closeable {
    val guard: DirectPathGuard
}

/** Observe both the default route and other networks, including VPNs and offline Wi-Fi. */
class AndroidPathMonitor internal constructor(
    private val context: Context, peer: Endpoint, private val permission: LocalNetworkPermissionController,
    private val report: (DirectPathState) -> Unit = {},
    private val adapterLookup: (String) -> AdapterInfo? = defaultAdapterLookup,
    private val bindSocket: (Network, Socket) -> Unit = { net, socket -> net.bindSocket(socket) }
) : MonitoredPath {
    constructor(
        context: Context, peer: Endpoint, permission: LocalNetworkPermissionController,
        report: (DirectPathState) -> Unit = {}
    ) : this(context, peer, permission, report, defaultAdapterLookup, { net, socket -> net.bindSocket(socket) })

    companion object {
        private val defaultAdapterLookup: (String) -> AdapterInfo? = { name ->
            NetworkInterface.getByName(name)?.let {
                AdapterInfo(it.isUp, it.isLoopback, it.isPointToPoint, it.inetAddresses.toList())
            }
        }
    }
    override val guard = DirectPathGuard(peer, permission)
    private val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    private val executor = context.mainExecutor
    @Volatile private var closed = false
    private val blockedNetworks = ConcurrentHashMap.newKeySet<Network>()
    private val proxyChange = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) = changed()
    }
    private inner class Changes : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) = changed()
        override fun onLost(network: Network) {
            blockedNetworks.remove(network)
            permission.networkLost(network.networkHandle)
            changed()
        }
        override fun onLosing(network: Network, maxMsToLive: Int) = changed()
        override fun onUnavailable() = changed()
        override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) = changed()
        override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) = changed()
        override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
            if (blocked) blockedNetworks.add(network) else blockedNetworks.remove(network)
            changed()
        }
    }

    private val default = Changes()
    private val all = Changes()
    private val subscription = permission.observe { changed() }

    init {
        try {
            ContextCompat.registerReceiver(context, proxyChange,
                IntentFilter(android.net.Proxy.PROXY_CHANGE_ACTION), ContextCompat.RECEIVER_NOT_EXPORTED)
            manager.registerDefaultNetworkCallback(default)
            val request = NetworkRequest.Builder()
            if (Build.VERSION.SDK_INT >= 30) request.clearCapabilities()
            else request.removeCapability(NET_CAPABILITY_NOT_VPN)
                .removeCapability(NET_CAPABILITY_TRUSTED).removeCapability(NET_CAPABILITY_NOT_RESTRICTED)
            manager.registerNetworkCallback(request.build(), all)
            recheck()
        } catch (_: RuntimeException) { close() }
    }

    private fun changed() {
        guard.pause()
        report(guard.state)
        // Do not synchronously query ConnectivityManager from its callback thread.
        executor.execute { if (!closed) recheck() }
    }

    fun recheck() {
        guard.changed { collect() }
        report(guard.state)
    }

    @Suppress("DEPRECATION")
    private fun collect(): Evidence {
        val networks = manager.allNetworks.toList()
        if (networks.isEmpty()) return Evidence(online = false)
        val snapshots = networks.mapNotNull { network ->
            if (network in blockedNetworks) return@mapNotNull null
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
        val matchingLan = snapshots.entries.filter { (_, pair) ->
            val (c, l) = pair
            (c.hasTransport(TRANSPORT_WIFI) || c.hasTransport(TRANSPORT_ETHERNET)) &&
                c.hasCapability(NET_CAPABILITY_NOT_VPN) && !c.hasTransport(TRANSPORT_VPN) &&
                !c.hasTransport(TRANSPORT_CELLULAR) &&
                l.linkAddresses.any { Prefix(it.address, it.prefixLength).matches(remote) }
        }
        val candidate = matchingLan.firstOrNull { (net, _) ->
            permission.grantForPath(guard.peer, net.networkHandle) != null
        } ?: matchingLan.firstOrNull() ?: snapshots.entries.firstOrNull { (net, pair) ->
            net == manager.activeNetwork &&
                (pair.first.hasTransport(TRANSPORT_WIFI) || pair.first.hasTransport(TRANSPORT_ETHERNET)) &&
                pair.first.hasCapability(NET_CAPABILITY_NOT_VPN) && !pair.first.hasTransport(TRANSPORT_VPN)
        } ?: return Evidence()
        val (lanNet, pair) = candidate
        val (caps, link) = pair
        val name = link.interfaceName ?: return Evidence()
        val adapter = adapterLookup(name) ?: return Evidence()
        if (!adapter.up || adapter.loopback || adapter.pointToPoint) return Evidence()
        val localAddresses = adapter.addresses
        val routes = link.routes.map { route ->
            val destination = route.destination
            val direct = route.getInterface() == name &&
                route.gateway?.isAnyLocalAddress != false &&
                (Build.VERSION.SDK_INT < 33 || route.type == RouteInfo.RTN_UNICAST)
            Route(Prefix(destination.address, destination.prefixLength), direct)
        }
        if (networks.toSet() != manager.allNetworks.toSet()) return Evidence()
        return Evidence(
            lanInterface = name.isNotBlank(),
            local = link.linkAddresses.filter { it.address in localAddresses }.map { Prefix(it.address, it.prefixLength) },
            routes = routes,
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
        subscription.close()
        guard.close()
        runCatching { context.unregisterReceiver(proxyChange) }
        runCatching { manager.unregisterNetworkCallback(default) }
        runCatching { manager.unregisterNetworkCallback(all) }
    }
}
