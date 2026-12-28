package dev.pane.app.data

import android.content.SharedPreferences
import androidx.core.content.edit
import com.google.gson.Gson
import dev.pane.app.api.AdvertisedRemoteEndpoint
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode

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
    val manual: String = "", val synced: List<AdvertisedRemoteEndpoint> = emptyList(),
    val last: String? = null, val lastMode: TransportPathMode? = null
) {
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
    private fun synced(id: String) = "synced_remote_endpoints_$id"
    private fun manual(id: String) = "manual_remote_endpoint_$id"
    private fun last(id: String) = "last_working_remote_$id"
    private fun mode(id: String) = "last_working_mode_$id"

    fun read(id: String): RemoteAddresses {
        val endpoints = runCatching {
            gson.fromJson(prefs.getString(synced(id), null), Array<AdvertisedRemoteEndpoint>::class.java)
                ?.filter { it.target() != null }
        }.getOrNull().orEmpty()
        return RemoteAddresses(prefs.getString(manual(id), null).orEmpty(), endpoints,
            prefs.getString(last(id), null), TransportPathMode.fromWire(prefs.getString(mode(id), null)))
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

    fun learn(id: String, info: RemoteAccessInfo) {
        val items = if (!info.enabled) emptyList() else buildList {
            addAll(info.endpoints)
            if (info.customEndpoint.isNotEmpty())
                add(AdvertisedRemoteEndpoint(info.customEndpoint, "custom", info.port, ""))
        }.filter {
            val target = it.target()
            target != null && (info.allowOverlay || target.mode != TransportPathMode.OVERLAY)
        }.distinctBy { it.target()?.authority() }
        prefs.edit {
            if (items.isEmpty()) remove(synced(id)) else putString(synced(id), gson.toJson(items))
            val previous = prefs.getString(last(id), null)
            if (previous != null && previous != prefs.getString(manual(id), null) &&
                items.none { it.target()?.authority() == previous }) {
                remove(last(id))
                remove(mode(id))
            }
        }
    }

    fun succeeded(id: String, target: RemoteTarget, verified: TransportPathMode) {
        if (target.mode == TransportPathMode.LAN || read(id).candidates.none { it.authority() == target.authority() }) return
        prefs.edit {
            putString(last(id), target.authority())
            putString(mode(id), verified.wire)
        }
    }

    /** Only removal or confirmed revocation invalidates the manual address. A route denial changes nothing. */
    fun forget(id: String) = prefs.edit {
        remove(synced(id))
        remove(manual(id))
        remove(last(id))
        remove(mode(id))
    }
}
