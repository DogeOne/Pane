package dev.pane.app.lan

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import dev.pane.app.netguard.Prefix
import dev.pane.app.netguard.isHardwareLan
import java.net.Inet4Address

private fun NetworkCapabilities.eligibleLan() =
    isHardwareLan() && !hasCapability(NetworkCapabilities.NET_CAPABILITY_CAPTIVE_PORTAL)

private fun LinkProperties.ipv4() = linkAddresses.filter { it.address is Inet4Address }
    .map { Prefix(it.address, it.prefixLength) }

@Suppress("DEPRECATION")
internal fun hardwareLans(context: Context): List<SweepLink> {
    val manager = context.getSystemService(ConnectivityManager::class.java) ?: return emptyList()
    return (listOfNotNull(manager.activeNetwork) + manager.allNetworks).distinct().mapNotNull { selected ->
        if (manager.getNetworkCapabilities(selected)?.eligibleLan() != true) return@mapNotNull null
        val prefixes = manager.getLinkProperties(selected)?.ipv4() ?: return@mapNotNull null
        SweepLink(prefixes, selected::bindSocket) { stop ->
            val callback = object : ConnectivityManager.NetworkCallback() {
                override fun onLost(network: Network) {
                    if (network == selected) stop()
                }
                override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
                    if (network == selected && !capabilities.eligibleLan()) stop()
                }
                override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) {
                    if (network == selected && properties.ipv4().toSet() != prefixes.toSet()) stop()
                }
                override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
                    if (network == selected && blocked) stop()
                }
            }
            val request = NetworkRequest.Builder()
                .removeCapability(NetworkCapabilities.NET_CAPABILITY_TRUSTED)
                .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED)
                .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
                .build()
            try {
                manager.registerNetworkCallback(request, callback)
                // Cover a loss/change between taking the snapshot and subscribing.
                if (manager.getNetworkCapabilities(selected)?.eligibleLan() != true ||
                    manager.getLinkProperties(selected)?.ipv4()?.toSet() != prefixes.toSet()) stop()
            } catch (_: RuntimeException) {
                stop()
            }
            AutoCloseable { runCatching { manager.unregisterNetworkCallback(callback) } }
        }
    }
}
