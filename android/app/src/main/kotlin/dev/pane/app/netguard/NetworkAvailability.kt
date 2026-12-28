package dev.pane.app.netguard

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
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
    val network = manager.activeNetwork
    val active = network?.let(manager::getNetworkCapabilities)
    val lan = manager.allNetworks.any {
        val caps = manager.getNetworkCapabilities(it)
        caps != null && caps.isHardwareLan() && !caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_CAPTIVE_PORTAL)
    }
    return NetworkAvailability(lan, active?.supportsRemote(false) == true, active?.supportsRemote(true) == true,
        network?.networkHandle)
}

/** One handoff consumes a single stable snapshot. Signal/bandwidth ticks do not reset the timer. */
@OptIn(FlowPreview::class)
internal suspend fun awaitNetwork(context: Context, snapshot: () -> NetworkAvailability,
                                  usable: (NetworkAvailability) -> Boolean) {
    val manager = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
    callbackFlow {
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) { trySend(Unit) }
            override fun onLost(network: Network) { trySend(Unit) }
            override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) { trySend(Unit) }
        }
        manager.registerDefaultNetworkCallback(callback)
        trySend(Unit)
        awaitClose { manager.unregisterNetworkCallback(callback) }
    }.conflate().map { snapshot() }.distinctUntilChanged().debounce(850).first { usable(it) && it == snapshot() }
}
