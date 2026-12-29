package dev.pane.app.data

import android.content.SharedPreferences
import androidx.core.content.edit
import com.google.gson.Gson
import dev.pane.app.api.AdvertisedRemoteEndpoint
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.protocol.PrefsRendezvousReplayCache
import dev.pane.app.protocol.Rendezvous
import dev.pane.app.protocol.RendezvousEndpoint
import dev.pane.app.transport.isValidSignalUrl
import dev.pane.app.transport.normalizeSignalUrl

/** The daemon may supply a bare address plus port or a complete custom authority. */
internal fun AdvertisedRemoteEndpoint.target(): RemoteTarget? {
    val explicit = TransportPathMode.fromWire(mode)
    if (explicit == TransportPathMode.LAN || (explicit == null && mode != "custom")) return null
    val authority = when {
        address.endsWith(']') -> "$address:$port"
        address.startsWith('[') -> address
        address.count { it == ':' } > 1 -> "[$address]:$port"
        ':' in address -> address
        else -> "$address:$port"
    }
    return runCatching { RemoteTarget.parse(authority, explicit) }.getOrNull()
        ?.takeIf { it.mode != TransportPathMode.LAN }
}

internal data class RemoteAddresses(
    val manual: String = "",
    val synced: List<AdvertisedRemoteEndpoint> = emptyList(),
    val last: String? = null,
    val lastMode: TransportPathMode? = null,
    val syncedSignalUrl: String = "",
    val manualSignalUrl: String = "",
    val stunServers: List<String> = emptyList(),
    val natType: String = "unknown",
    val signalConnected: Boolean = false,
    val allowOverlay: Boolean = false
) {
    val effectiveSignalUrl: String get() = manualSignalUrl.ifEmpty { syncedSignalUrl }

    // Ordinary private IPs can only be stored after explicit mesh confirmation in the editor.
    val manualTarget = manual.takeIf { it.isNotEmpty() }?.let {
        runCatching {
            val parsed = RemoteTarget.parse(it)
            if (parsed.mode == TransportPathMode.LAN) RemoteTarget.parse(it, TransportPathMode.OVERLAY) else parsed
        }.getOrNull()
    }
    val candidates = buildList {
        manualTarget?.let { add(it) }
        val learned = synced.mapNotNull { it.target() }
        learned.firstOrNull { it.authority() == last }?.let { add(it) }
        addAll(learned.sortedBy { it.mode.ordinal })
    }.distinctBy { (it.address?.hostAddress ?: it.host) to it.port }
}

internal fun buildConnectPlan(lan: Endpoint?, hasLan: Boolean, remote: RemoteAddresses): List<RemoteTarget> =
    buildList {
        if (hasLan && lan != null) add(RemoteTarget.lan(lan))
        addAll(remote.candidates)
    }

/** All writes are per paired host. A disabled PC setting never erases the user's override. */
internal class RemoteEndpointStore(private val prefs: SharedPreferences) {
    private val gson = Gson()
    val replayCache = PrefsRendezvousReplayCache(prefs)

    private fun synced(id: String) = "synced_remote_endpoints_$id"
    private fun manual(id: String) = "manual_remote_endpoint_$id"
    private fun last(id: String) = "last_working_remote_$id"
    private fun mode(id: String) = "last_working_mode_$id"
    private fun syncedSignalUrl(id: String) = "synced_signal_url_$id"
    private fun manualSignalUrl(id: String) = "manual_signal_url_$id"
    private fun stunServers(id: String) = "synced_stun_servers_$id"
    private fun natType(id: String) = "synced_nat_type_$id"
    private fun signalConnected(id: String) = "synced_signal_connected_$id"
    private fun allowOverlay(id: String) = "synced_allow_overlay_$id"

    fun read(id: String): RemoteAddresses {
        val endpoints = runCatching {
            gson.fromJson(prefs.getString(synced(id), null), Array<AdvertisedRemoteEndpoint>::class.java)
                ?.filter { it.target() != null }
        }.getOrNull().orEmpty()
        val stuns = runCatching {
            gson.fromJson(prefs.getString(stunServers(id), null), Array<String>::class.java)?.toList()
        }.getOrNull().orEmpty()
        val syncedSignal = prefs.getString(syncedSignalUrl(id), null).orEmpty()
            .takeIf { isValidSignalUrl(it) }.orEmpty()
        val manualSignal = prefs.getString(manualSignalUrl(id), null).orEmpty()
            .takeIf { isValidSignalUrl(it) }.orEmpty()
        val nat = prefs.getString(natType(id), null)?.takeIf { Rendezvous.isValidNatType(it) } ?: "unknown"
        return RemoteAddresses(
            manual = prefs.getString(manual(id), null).orEmpty(),
            synced = endpoints,
            last = prefs.getString(last(id), null),
            lastMode = TransportPathMode.fromWire(prefs.getString(mode(id), null)),
            syncedSignalUrl = syncedSignal,
            manualSignalUrl = manualSignal,
            stunServers = stuns,
            natType = nat,
            signalConnected = prefs.getBoolean(signalConnected(id), false),
            allowOverlay = prefs.getBoolean(allowOverlay(id), false)
        )
    }

    fun setManual(id: String, value: String, overlay: Boolean = false) {
        val address = value.takeIf { it.isNotEmpty() }?.let {
            val target = RemoteTarget.parse(it, if (overlay) TransportPathMode.OVERLAY else null)
            require(target.mode != TransportPathMode.LAN)
            target.authority()
        }
        prefs.edit {
            if (address == null) remove(manual(id)) else putString(manual(id), address)
            if (prefs.getString(last(id), null) == prefs.getString(manual(id), null)) {
                remove(last(id))
                remove(mode(id))
            }
        }
    }

    fun setManualSignalUrl(id: String, url: String) {
        val normalized = normalizeSignalUrl(url)
        prefs.edit {
            if (normalized.isEmpty()) remove(manualSignalUrl(id))
            else putString(manualSignalUrl(id), normalized)
        }
    }

    fun learn(id: String, info: RemoteAccessInfo) {
        val items = if (!info.enabled) emptyList() else buildList {
            addAll(info.endpoints)
            if (info.customEndpoint.isNotEmpty())
                add(AdvertisedRemoteEndpoint(info.customEndpoint, "custom", info.port, ""))
        }.filter {
            val target = it.target()
            target != null && (info.allowOverlay || target.mode != TransportPathMode.OVERLAY)
        }.distinctBy { it.target()?.authority() }
        val signal = if (info.enabled && isValidSignalUrl(info.signalUrl)) normalizeSignalUrl(info.signalUrl) else ""
        val nat = if (info.enabled && Rendezvous.isValidNatType(info.natType)) info.natType else "unknown"
        prefs.edit {
            if (items.isEmpty()) remove(synced(id)) else putString(synced(id), gson.toJson(items))
            if (signal.isEmpty()) remove(syncedSignalUrl(id)) else putString(syncedSignalUrl(id), signal)
            if (!info.enabled || info.stunServers.isEmpty()) remove(stunServers(id))
            else putString(stunServers(id), gson.toJson(info.stunServers))
            if (!info.enabled) {
                remove(natType(id))
                remove(signalConnected(id))
                remove(allowOverlay(id))
            } else {
                putString(natType(id), nat)
                putBoolean(signalConnected(id), info.signalConnected)
                putBoolean(allowOverlay(id), info.allowOverlay)
            }
            val previous = prefs.getString(last(id), null)
            if (previous != null && previous != prefs.getString(manual(id), null) &&
                items.none { it.target()?.authority() == previous }) {
                remove(last(id))
                remove(mode(id))
            }
        }
    }

    fun applyRendezvous(
        id: String,
        natType: String,
        endpoints: List<RendezvousEndpoint>,
        allowOverlay: Boolean
    ): List<RemoteTarget> {
        val parsed = endpoints.mapNotNull { ep ->
            val explicit = TransportPathMode.fromWire(ep.mode) ?: return@mapNotNull null
            if (explicit == TransportPathMode.LAN) return@mapNotNull null
            if (!allowOverlay && explicit == TransportPathMode.OVERLAY) return@mapNotNull null
            val target = runCatching { RemoteTarget.parse(ep.address, explicit) }.getOrNull()
                ?.takeIf { it.mode != TransportPathMode.LAN } ?: return@mapNotNull null
            AdvertisedRemoteEndpoint(target.authority(), target.mode.wire, target.port, "") to target
        }.distinctBy { it.second.authority() }
        val validNat = natType.takeIf { Rendezvous.isValidNatType(it) } ?: "unknown"
        prefs.edit {
            if (parsed.isNotEmpty()) {
                putString(synced(id), gson.toJson(parsed.map { it.first }))
                val previous = prefs.getString(last(id), null)
                if (previous != null && previous != prefs.getString(manual(id), null) &&
                    parsed.none { it.second.authority() == previous }) {
                    remove(last(id))
                    remove(mode(id))
                }
            }
            putString(natType(id), validNat)
            putBoolean(signalConnected(id), true)
        }
        return parsed.map { it.second }.sortedBy { it.mode.ordinal }
    }

    fun succeeded(id: String, target: RemoteTarget, verified: TransportPathMode) {
        if (target.mode == TransportPathMode.LAN || read(id).candidates.none { it.authority() == target.authority() }) return
        prefs.edit {
            putString(last(id), target.authority())
            putString(mode(id), verified.wire)
        }
    }

    /** Only removal or confirmed revocation invalidates the manual address. A route denial changes nothing. */
    fun forget(id: String) {
        replayCache.forget(id)
        prefs.edit {
            remove(synced(id))
            remove(manual(id))
            remove(last(id))
            remove(mode(id))
            remove(syncedSignalUrl(id))
            remove(manualSignalUrl(id))
            remove(stunServers(id))
            remove(natType(id))
            remove(signalConnected(id))
            remove(allowOverlay(id))
        }
    }
}
