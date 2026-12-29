package dev.pane.app.netguard

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.Build
import kotlinx.coroutines.FlowPreview
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.flow.*

/** For candidate selection only. Every socket still requires fresh evidence from AndroidPathMonitor. */
internal data class NetworkAvailability(
    val lan: Boolean, val wan: Boolean, val overlay: Boolean, val handle: Long?
)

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
    for (net in networks) {
        val caps = manager.getNetworkCapabilities(net) ?: continue
        if (caps.isHardwareLan() && !caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_CAPTIVE_PORTAL)) lan = true
        if (caps.supportsRemote(false)) wan = true
        if (caps.supportsRemote(true)) overlay = true
    }
    return NetworkAvailability(lan, wan, overlay, active?.networkHandle)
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
    val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    callbackFlow {
        val defaultCallback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) { trySend(Unit) }
            override fun onLost(network: Network) { trySend(Unit) }
            override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) { trySend(Unit) }
        }
        val allCallback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) { trySend(Unit) }
            override fun onLost(network: Network) { trySend(Unit) }
            override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) { trySend(Unit) }
        }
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
    }.conflate().map { snapshot() }.distinctUntilChanged().debounce(850).first { usable(it) && it == snapshot() }
}
