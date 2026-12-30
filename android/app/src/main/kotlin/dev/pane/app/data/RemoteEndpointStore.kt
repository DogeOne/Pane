package dev.pane.app.data

import android.annotation.SuppressLint
import android.content.SharedPreferences
import androidx.core.content.edit
import com.google.gson.Gson
import dev.pane.app.api.AdvertisedRemoteEndpoint
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.protocol.PrefsRendezvousReplayCache
import dev.pane.app.protocol.PrefsSignalReplayCache
import dev.pane.app.protocol.base64Url
import dev.pane.app.protocol.decodeUrl
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.protocol.Rendezvous
import dev.pane.app.protocol.RendezvousEndpoint
import dev.pane.app.protocol.RendezvousMessage
import dev.pane.app.protocol.RendezvousReplayCapacityException
import dev.pane.app.transport.isValidSignalUrl
import dev.pane.app.transport.normalizeSignalUrl
import java.time.Instant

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
    val announced: List<AdvertisedRemoteEndpoint> = emptyList(),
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
    val hasRemotePath: Boolean get() = candidates.isNotEmpty() || effectiveSignalUrl.isNotEmpty()

    // Ordinary private IPs can only be stored after explicit mesh confirmation in the editor.
    val manualTarget = manual.takeIf { it.isNotEmpty() }?.let {
        runCatching {
            val parsed = RemoteTarget.parse(it)
            if (parsed.mode == TransportPathMode.LAN) RemoteTarget.parse(it, TransportPathMode.OVERLAY) else parsed
        }.getOrNull()
    }
    val candidates = buildList {
        manualTarget?.let { add(it) }
        val learned = (synced + announced).mapNotNull { ep ->
            ep.target()?.takeIf { allowOverlay || it.mode != TransportPathMode.OVERLAY }
        }
        val lastKey = last?.let { authority ->
            runCatching { RemoteTarget.parse(authority, lastMode?.takeIf { it == TransportPathMode.OVERLAY }) }
                .getOrNull()?.canonicalKey()
        }
        learned.firstOrNull {
            it.authority() == last || (lastKey != null && it.canonicalKey() == lastKey)
        }?.let { add(it) }
        addAll(learned.sortedBy { it.mode.ordinal })
    }.distinctBy { it.canonicalKey() }
}

/** Retain the preferred first route and the original order within each family. */
internal fun interleaveRoutes(routes: List<RemoteTarget>): List<RemoteTarget> {
    val families = routes.groupBy { it.mode }.values.map { ArrayDeque(it) }
    return buildList {
        while (size < routes.size) families.forEach { queue -> queue.removeFirstOrNull()?.let(::add) }
    }
}

internal fun buildConnectPlan(lan: Endpoint?, hasLan: Boolean, remote: RemoteAddresses): List<RemoteTarget> =
    buildList {
        if (hasLan && lan != null) add(RemoteTarget.lan(lan))
        addAll(remote.candidates)
    }

internal data class RendezvousApplyResult(val applied: Boolean, val targets: List<RemoteTarget>)

/** All writes are per paired host. A disabled PC setting never erases the user's override. */
internal class RemoteEndpointStore(private val prefs: SharedPreferences) {
    private val gson = Gson()
    val replayCache = PrefsRendezvousReplayCache(prefs)
    val signalReplay = PrefsSignalReplayCache(prefs)

    // Room's pairing pin is always authoritative, even after a restore or a torn preference write.
    fun hostSpki(id: String, pin: String): ByteArray? = runCatching {
        prefs.getString("host_spki_$id", null)?.decodeUrl(44)?.takeIf { it.sha256().hex() == pin }
    }.getOrNull()

    fun rememberSpki(id: String, pin: String, spki: ByteArray) = synchronized(replayCache.lock) {
        require(spki.size == 44 && spki.sha256().hex() == pin)
        prefs.edit { putString("host_spki_$id", spki.base64Url()) }
    }

    private fun synced(id: String) = "synced_remote_endpoints_$id"
    private fun announced(id: String) = "announced_remote_endpoints_$id"
    private fun announcedIssuedAt(id: String) = "announced_issued_at_$id"
    private fun manual(id: String) = "manual_remote_endpoint_$id"
    private fun last(id: String) = "last_working_remote_$id"
    private fun mode(id: String) = "last_working_mode_$id"
    private fun syncedSignalUrl(id: String) = "synced_signal_url_$id"
    private fun manualSignalUrl(id: String) = "manual_signal_url_$id"
    private fun stunServers(id: String) = "synced_stun_servers_$id"
    private fun natType(id: String) = "synced_nat_type_$id"
    private fun signalConnectedOrigin(id: String) = "synced_signal_connected_origin_$id"
    private fun allowOverlay(id: String) = "synced_allow_overlay_$id"

    private fun decodeEndpoints(raw: String?): List<AdvertisedRemoteEndpoint> = runCatching {
        gson.fromJson(raw, Array<AdvertisedRemoteEndpoint>::class.java)?.filter { it.target() != null }
    }.getOrNull().orEmpty()

    private fun matchesKey(authority: String?, mode: TransportPathMode?, keys: Set<Pair<String, Int>>): Boolean {
        if (authority == null) return false
        val parsed = runCatching {
            RemoteTarget.parse(authority, mode?.takeIf { it == TransportPathMode.OVERLAY })
        }.getOrNull() ?: return false
        return parsed.canonicalKey() in keys
    }

    fun read(id: String): RemoteAddresses {
        val syncedEndpoints = decodeEndpoints(prefs.getString(synced(id), null))
        val announcedEndpoints = decodeEndpoints(prefs.getString(announced(id), null))
        val stuns = runCatching {
            gson.fromJson(prefs.getString(stunServers(id), null), Array<String>::class.java)?.toList()
        }.getOrNull().orEmpty()
        val syncedSignal = prefs.getString(syncedSignalUrl(id), null).orEmpty()
            .takeIf { isValidSignalUrl(it) }.orEmpty()
        val manualSignal = prefs.getString(manualSignalUrl(id), null).orEmpty()
            .takeIf { isValidSignalUrl(it) }.orEmpty()
        val effectiveSignal = manualSignal.ifEmpty { syncedSignal }
        val connectedOrigin = prefs.getString(signalConnectedOrigin(id), null).orEmpty()
        val nat = prefs.getString(natType(id), null)?.takeIf { Rendezvous.isValidNatType(it) } ?: "unknown"
        return RemoteAddresses(
            manual = prefs.getString(manual(id), null).orEmpty(),
            synced = syncedEndpoints,
            announced = announcedEndpoints,
            last = prefs.getString(last(id), null),
            lastMode = TransportPathMode.fromWire(prefs.getString(mode(id), null)),
            syncedSignalUrl = syncedSignal,
            manualSignalUrl = manualSignal,
            stunServers = stuns,
            natType = nat,
            signalConnected = effectiveSignal.isNotEmpty() && connectedOrigin == effectiveSignal,
            allowOverlay = prefs.getBoolean(allowOverlay(id), false)
        )
    }

    fun latestAnnouncedIssuedAt(id: String): Instant? =
        prefs.getString(announcedIssuedAt(id), null)?.let { runCatching { Instant.parse(it) }.getOrNull() }

    fun setManual(id: String, value: String, overlay: Boolean = false) {
        val address = value.takeIf { it.isNotEmpty() }?.let {
            val target = RemoteTarget.parse(it, if (overlay) TransportPathMode.OVERLAY else null)
            require(target.mode != TransportPathMode.LAN)
            target.authority()
        }
        prefs.edit {
            val previousManual = prefs.getString(manual(id), null)
            if (address == null) remove(manual(id)) else putString(manual(id), address)
            if (prefs.getString(last(id), null) == previousManual && previousManual != null) {
                remove(last(id))
                remove(mode(id))
            }
        }
    }

    fun setManualSignalUrl(id: String, url: String) {
        val normalized = normalizeSignalUrl(url)
        val syncedSignal = prefs.getString(syncedSignalUrl(id), null).orEmpty()
            .takeIf { isValidSignalUrl(it) }.orEmpty()
        val nextEffective = normalized.ifEmpty { syncedSignal }
        prefs.edit {
            if (normalized.isEmpty()) remove(manualSignalUrl(id))
            else putString(manualSignalUrl(id), normalized)
            val connectedOrigin = prefs.getString(signalConnectedOrigin(id), null).orEmpty()
            if (nextEffective.isEmpty() || connectedOrigin != nextEffective) {
                remove(signalConnectedOrigin(id))
            }
        }
    }

    fun permits(id: String, target: RemoteTarget): Boolean =
        target.mode != TransportPathMode.OVERLAY || prefs.getBoolean(allowOverlay(id), false) ||
            read(id).manualTarget?.canonicalKey() == target.canonicalKey()

    fun learn(id: String, info: RemoteAccessInfo) = synchronized(replayCache.lock) {
        val items = if (!info.enabled) emptyList() else buildList {
            addAll(info.endpoints)
            if (info.customEndpoint.isNotEmpty())
                add(AdvertisedRemoteEndpoint(info.customEndpoint, "custom", info.port, ""))
        }.filter {
            val target = it.target()
            target != null && (info.allowOverlay || target.mode != TransportPathMode.OVERLAY)
        }.distinctBy { it.target()?.canonicalKey() }

        val existingAnnounced = if (!info.enabled) emptyList() else decodeEndpoints(prefs.getString(announced(id), null))
            .filter { ep ->
                val target = ep.target()
                target != null && (info.allowOverlay || target.mode != TransportPathMode.OVERLAY)
            }
        val signal = if (info.enabled && isValidSignalUrl(info.signalUrl)) normalizeSignalUrl(info.signalUrl) else ""
        val nat = if (info.enabled && Rendezvous.isValidNatType(info.natType)) info.natType else "unknown"
        val manualSignal = prefs.getString(manualSignalUrl(id), null).orEmpty()
            .takeIf { isValidSignalUrl(it) }.orEmpty()
        val retainedKeys = (items + existingAnnounced).mapNotNull { it.target()?.canonicalKey() }.toSet()

        prefs.edit {
            if (items.isEmpty()) remove(synced(id)) else putString(synced(id), gson.toJson(items))
            if (!info.enabled) {
                remove(announced(id))
                remove(syncedSignalUrl(id))
                remove(stunServers(id))
                remove(natType(id))
                remove(allowOverlay(id))
                val connectedOrigin = prefs.getString(signalConnectedOrigin(id), null).orEmpty()
                if (manualSignal.isEmpty() || connectedOrigin != manualSignal) {
                    remove(signalConnectedOrigin(id))
                }
            } else {
                if (existingAnnounced.isEmpty()) remove(announced(id))
                else putString(announced(id), gson.toJson(existingAnnounced))
                if (signal.isEmpty()) remove(syncedSignalUrl(id)) else putString(syncedSignalUrl(id), signal)
                if (info.stunServers.isEmpty()) remove(stunServers(id))
                else putString(stunServers(id), gson.toJson(info.stunServers))
                putString(natType(id), nat)
                putBoolean(allowOverlay(id), info.allowOverlay)
                val connectedOrigin = prefs.getString(signalConnectedOrigin(id), null).orEmpty()
                if (info.signalConnected && signal.isNotEmpty()) {
                    if (manualSignal.isEmpty() || manualSignal == signal) {
                        putString(signalConnectedOrigin(id), signal)
                    }
                } else if (connectedOrigin.isNotEmpty() && connectedOrigin != manualSignal) {
                    remove(signalConnectedOrigin(id))
                }
            }
            val previous = prefs.getString(last(id), null)
            val previousMode = TransportPathMode.fromWire(prefs.getString(mode(id), null))
            if (previous != null && previous != prefs.getString(manual(id), null) &&
                !matchesKey(previous, previousMode, retainedKeys)) {
                remove(last(id))
                remove(mode(id))
            }
        }
    }

    fun applyRendezvous(message: RendezvousMessage, now: Instant, signalOrigin: String) =
        applyRendezvous(message.hostId, message.issuedAt, message.natType, message.endpoints.orEmpty(),
            signalOrigin = signalOrigin) { editor -> replayCache.stageAnnouncement(editor, message, now) }

    /**
     * Applies a verified signed endpoint_announce if its signed [issuedAt] is strictly newer than any
     * previously applied announcement for [id]. Replaces the dynamic announced set (including empty
     * withdrawal) without erasing diagnostic-synced endpoints.
     */
    @SuppressLint("ApplySharedPref", "UseKtx")
    fun applyRendezvous(
        id: String,
        issuedAt: Instant,
        natType: String,
        endpoints: List<RendezvousEndpoint>,
        allowOverlay: Boolean = true,
        signalOrigin: String = "",
        stageNonce: (SharedPreferences.Editor) -> Boolean = { true }
    ): RendezvousApplyResult = synchronized(replayCache.lock) {
        val overlayPermitted = allowOverlay && prefs.getBoolean(allowOverlay(id), false)
        val rejected = RendezvousApplyResult(applied = false, targets = emptyList())
        val previousIssued = latestAnnouncedIssuedAt(id)
        if (previousIssued != null && !issuedAt.isAfter(previousIssued)) {
            return rejected
        }
        val parsed = endpoints.mapNotNull { ep ->
            val explicit = TransportPathMode.fromWire(ep.mode) ?: return@mapNotNull null
            if (explicit == TransportPathMode.LAN) return@mapNotNull null
            if (!overlayPermitted && explicit == TransportPathMode.OVERLAY) return@mapNotNull null
            val target = runCatching { RemoteTarget.parse(ep.address, explicit) }.getOrNull()
                ?.takeIf { it.mode != TransportPathMode.LAN } ?: return@mapNotNull null
            AdvertisedRemoteEndpoint(target.authority(), target.mode.wire, target.port, "") to target
        }.distinctBy { it.second.canonicalKey() }

        val validNat = natType.takeIf { Rendezvous.isValidNatType(it) } ?: "unknown"
        val normalizedOrigin = signalOrigin.takeIf { it.isNotEmpty() && isValidSignalUrl(it) }
            ?.let(::normalizeSignalUrl).orEmpty()
        val syncedKeys = decodeEndpoints(prefs.getString(synced(id), null))
            .mapNotNull { it.target()?.takeIf { t -> overlayPermitted || t.mode != TransportPathMode.OVERLAY }?.canonicalKey() }
        val retainedKeys = (syncedKeys + parsed.map { it.second.canonicalKey() }).toSet()

        val previous = prefs.getString(last(id), null)
        val previousMode = TransportPathMode.fromWire(prefs.getString(mode(id), null))
        val dropLast = previous != null && previous != prefs.getString(manual(id), null) &&
            !matchesKey(previous, previousMode, retainedKeys)
        val editor = prefs.edit()
        try {
            if (!stageNonce(editor)) return rejected
        } catch (_: RendezvousReplayCapacityException) {
            return rejected
        }
        val changes = buildMap<String, String?> {
            put(announced(id), if (parsed.isEmpty()) null else gson.toJson(parsed.map { it.first }))
            put(announcedIssuedAt(id), issuedAt.toString())
            put(natType(id), validNat)
            if (normalizedOrigin.isNotEmpty()) put(signalConnectedOrigin(id), normalizedOrigin)
            if (dropLast) {
                put(last(id), null)
                put(mode(id), null)
            }
        }
        changes.forEach { (key, value) -> editor.putString(key, value) }
        if (!replayCache.commitStrings(editor, id, changes.keys)) return rejected
        RendezvousApplyResult(applied = true, targets = parsed.map { it.second }.sortedBy { it.mode.ordinal })
    }

    fun succeeded(id: String, target: RemoteTarget, verified: TransportPathMode) {
        if (target.mode == TransportPathMode.LAN ||
            read(id).candidates.none { it.canonicalKey() == target.canonicalKey() }) return
        prefs.edit {
            putString(last(id), target.authority())
            putString(mode(id), verified.wire)
        }
    }

    /** Only removal or confirmed revocation invalidates the manual address. A route denial changes nothing. */
    fun forget(id: String) {
        replayCache.forget(id) {
            remove("host_spki_$id")
            remove(PrefsSignalReplayCache.PREFIX + id)
            remove(synced(id))
            remove(announced(id))
            remove(announcedIssuedAt(id))
            remove(manual(id))
            remove(last(id))
            remove(mode(id))
            remove(syncedSignalUrl(id))
            remove(manualSignalUrl(id))
            remove(stunServers(id))
            remove(natType(id))
            remove(signalConnectedOrigin(id))
            remove(allowOverlay(id))
        }
    }
}
