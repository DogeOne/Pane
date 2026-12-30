package dev.pane.app.netguard

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.Build
import kotlinx.coroutines.FlowPreview
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.flow.*
import java.net.Inet6Address

/** For candidate selection only. Every socket still requires fresh evidence from AndroidPathMonitor. */
internal data class NetworkAvailability(
    val lan: Boolean, val wan: Boolean, val overlay: Boolean, val handle: Long?,
    val hasGlobalIpv6: Boolean = false,
    // System routing can reach an overlay even on ordinary Internet. Only show an active VPN as active.
    val overlayActive: Boolean = false
)

internal fun ConnectivityManager.hasGlobalIpv6(network: Network) =
    getLinkProperties(network)?.linkAddresses?.any {
        val ip = it.address
        ip is Inet6Address && (ip.address[0].toInt() and 0xe0) == 0x20 // 2000::/3
    } == true

@Suppress("DEPRECATION")
internal fun networkAvailability(context: Context): NetworkAvailability {
    val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    val active = manager.activeNetwork
    val networks = buildList {
        if (active != null) add(active)
        addAll(manager.allNetworks)
    }.distinct()
    var lan = false
    var wan = false
    var overlay = false
    var ipv6 = false
    var overlayActive = false
    for (net in networks) {
        val caps = manager.getNetworkCapabilities(net) ?: continue
        if (caps.isHardwareLan() && !caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_CAPTIVE_PORTAL)) lan = true
        if (caps.supportsRemote(false)) {
            wan = true
            ipv6 = ipv6 || manager.hasGlobalIpv6(net)
        }
        if (caps.supportsRemote(true)) {
            overlay = true
            if (net == active && caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) overlayActive = true
        }
    }
    return NetworkAvailability(lan, wan, overlay, active?.networkHandle, ipv6, overlayActive)
}

@Suppress("DEPRECATION")
internal fun selectPhysicalWanNetwork(context: Context): Network? {
    val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    val active = manager.activeNetwork
    val activeCaps = active?.let(manager::getNetworkCapabilities)
    if (active != null && activeCaps != null && activeCaps.supportsRemote(false)) return active
    return manager.allNetworks
        .mapNotNull { net -> manager.getNetworkCapabilities(net)?.let { net to it } }
        .filter { (_, caps) -> caps.supportsRemote(false) }
        .maxWithOrNull(compareBy(
            { (_, caps) -> if (caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)) 1 else 0 },
            { (_, caps) ->
                when {
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> 3
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> 2
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> 1
                    else -> 0
                }
            }
        ))?.first
}

/** One handoff consumes a single stable snapshot. Signal/bandwidth ticks do not reset the timer. */
@OptIn(FlowPreview::class)
internal suspend fun awaitNetwork(context: Context, snapshot: () -> NetworkAvailability,
                                  usable: (NetworkAvailability) -> Boolean) {
    networkChanges(context, snapshot).debounce(850).first { usable(it) && it == snapshot() }
}

internal fun networkChanges(context: Context, snapshot: () -> NetworkAvailability): Flow<NetworkAvailability> {
    val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    return callbackFlow {
        fun changes() = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) { trySend(Unit) }
            override fun onLost(network: Network) { trySend(Unit) }
            override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) { trySend(Unit) }
            override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) { trySend(Unit) }
        }
        val defaultCallback = changes()
        val allCallback = changes()
        manager.registerDefaultNetworkCallback(defaultCallback)
        val request = NetworkRequest.Builder().apply {
            if (Build.VERSION.SDK_INT >= 30) clearCapabilities()
            else removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
                .removeCapability(NetworkCapabilities.NET_CAPABILITY_TRUSTED)
                .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED)
        }.build()
        runCatching { manager.registerNetworkCallback(request, allCallback) }
        trySend(Unit)
        awaitClose {
            runCatching { manager.unregisterNetworkCallback(defaultCallback) }
            runCatching { manager.unregisterNetworkCallback(allCallback) }
        }
    }.conflate().map { snapshot() }.distinctUntilChanged()
}
