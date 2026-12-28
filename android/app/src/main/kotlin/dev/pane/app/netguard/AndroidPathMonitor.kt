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
import java.net.Proxy
import java.net.ProxySelector
import java.net.NetworkInterface
import java.net.URI
import java.util.concurrent.ConcurrentHashMap

interface MonitoredPath : Closeable {
    val guard: DirectPathGuard
}

/** Observe both the default route and other networks, including VPNs and offline Wi-Fi. */
class AndroidPathMonitor(
    private val context: Context, peer: Endpoint, private val permission: LocalNetworkPermissionController,
    private val report: (DirectPathState) -> Unit = {}
) : MonitoredPath {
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
        val active = manager.activeNetwork ?: return Evidence(online = false)
        val networks = manager.allNetworks.toList()
        if (active !in networks || active in blockedNetworks || manager.boundNetworkForProcess != null) return Evidence()
        val snapshots = networks.associateWith { network ->
            val caps = manager.getNetworkCapabilities(network) ?: return Evidence()
            val links = manager.getLinkProperties(network) ?: return Evidence()
            caps to links
        }
        val (caps, link) = snapshots.getValue(active)
        val name = link.interfaceName ?: return Evidence()
        val adapter = NetworkInterface.getByName(name) ?: return Evidence()
        if (!adapter.isUp || adapter.isLoopback || adapter.isPointToPoint) return Evidence()
        val localAddresses = adapter.inetAddresses.toList()
        val routes = snapshots.flatMap { (network, pair) ->
            pair.second.routes.map { route ->
                val destination = route.destination
                val direct = network == active && route.getInterface() == name &&
                    route.gateway?.isAnyLocalAddress != false &&
                    (Build.VERSION.SDK_INT < 33 || route.type == RouteInfo.RTN_UNICAST)
                Route(Prefix(destination.address, destination.prefixLength), direct)
            }
        }
        val proxy = manager.defaultProxy != null || snapshots.values.any { it.second.httpProxy != null } ||
            listOf("http.proxyHost", "https.proxyHost", "socksProxyHost", "proxyHost").any {
                !System.getProperty(it).isNullOrBlank()
            } || selectorRisk()
        if (active != manager.activeNetwork || networks.toSet() != manager.allNetworks.toSet()) return Evidence()
        return Evidence(
            lanInterface = name.isNotBlank() && (caps.hasTransport(TRANSPORT_WIFI) || caps.hasTransport(TRANSPORT_ETHERNET)) &&
                caps.hasCapability(NET_CAPABILITY_NOT_VPN) && !caps.hasTransport(TRANSPORT_CELLULAR),
            local = link.linkAddresses.filter { it.address in localAddresses }.map { Prefix(it.address, it.prefixLength) },
            routes = routes,
            networkHandle = active.networkHandle,
            proxy = proxy,
            vpn = snapshots.values.any { it.first.hasTransport(TRANSPORT_VPN) },
            redirect = snapshots.values.any { (c, l) ->
                l.isPrivateDnsActive || l.privateDnsServerName != null || c.hasCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            }
        )
    }

    private fun selectorRisk(): Boolean {
        val selector = ProxySelector.getDefault() ?: return true
        return listOf("http", "https", "socket").any {
            val choices = selector.select(URI(it + "://" + guard.peer.authority()))
            choices.isNullOrEmpty() || choices.any { choice -> choice.type() != Proxy.Type.DIRECT }
        }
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
