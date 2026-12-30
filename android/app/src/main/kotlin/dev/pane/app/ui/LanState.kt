package dev.pane.app.ui

import androidx.annotation.StringRes
import com.google.gson.JsonObject
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.data.FavoriteEntity
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.NetworkAvailability
import dev.pane.app.protocol.*
import java.net.Inet6Address
import java.time.Instant

private const val PAIR_URI = "pane://pair?invite="
internal class ExpiredInvite : IllegalArgumentException()

internal fun parseInvite(input: String, now: Instant = Instant.now()): JsonObject {
    val text = input.trim()
    require(text.length in 1..65536)
    val bytes = if (text.startsWith(PAIR_URI)) text.removePrefix(PAIR_URI).decodeUrl()
        else text.encodeToByteArray(throwOnInvalidSequence = true)
    val value = Wire.parse(bytes).asJsonObject
    if (Instant.parse(value.string("expiresAt")) <= now) throw ExpiredInvite()
    PairingExchange.validateInvite(value, now)
    return value
}

internal enum class Screen(@param:StringRes @get:StringRes val title: Int) {
    COMPUTERS(R.string.app_name), PAIR(R.string.pair_computer), SHARES(R.string.shares),
    FOLDER(R.string.files), PLAYER(R.string.player), IMAGE(R.string.image_viewer),
    TEXT_VIEWER(R.string.text_viewer), PDF_VIEWER(R.string.pdf_viewer), DOC_VIEWER(R.string.doc_viewer),
    INSTALL(R.string.install_apk), REMOTE_DESKTOP(R.string.remote_native)
}

internal enum class Connection(@param:StringRes @get:StringRes val labelRes: Int) {
    VERIFIED(R.string.connection_verified),
    CHECKING(R.string.connection_checking),
    UNVERIFIED(R.string.connection_unverified),
    PROXY(R.string.connection_proxy),
    PERMISSION(R.string.connection_permission),
    OFFLINE(R.string.connection_offline),
    REVOKED(R.string.connection_revoked);

    companion object {
        fun from(state: DirectPathState) = when (state) {
            DirectPathState.VERIFIED_LAN, DirectPathState.VERIFIED_WAN_IPV6,
            DirectPathState.VERIFIED_WAN_IPV4, DirectPathState.VERIFIED_OVERLAY, DirectPathState.VERIFIED_P2P -> VERIFIED
            DirectPathState.PAUSED_NETWORK_CHANGE -> CHECKING
            DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE -> UNVERIFIED
            DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK -> PROXY
            DirectPathState.PAUSED_LAN_PERMISSION_MISSING -> PERMISSION
            DirectPathState.OFFLINE -> OFFLINE
        }
    }
}

internal data class Computer(val id: String, val name: String, val revoked: Boolean)

internal enum class ConnectDiagnosis(@param:StringRes @get:StringRes val hint: Int?) {
    NONE(null),
    LAN_NOT_FOUND_ON_SUBNET(R.string.diagnosis_lan_missing),
    PHONE_NO_IPV6(R.string.diagnosis_no_ipv6),
    WAN_INBOUND_BLOCKED_OR_OFFLINE(R.string.diagnosis_wan_unreachable),
    SYMMETRIC_NAT(R.string.symmetric_nat_hint),
    P2P_FAILED(R.string.diagnosis_p2p_failed),
    SIGNAL_UNREACHABLE(R.string.diagnosis_signal_unreachable),
    SIGNAL_NO_ANNOUNCEMENT(R.string.diagnosis_no_announcement)
}

/** Accumulate evidence only for this connection attempt. Concurrent relay polls can only add evidence. */
internal class ConnectEvidence {
    var lanSweepExhausted = false
    val remoteAttempts = mutableListOf<RemoteTarget>()
    @Volatile var signalQueried = false
    @Volatile var signalResponded = false
    var announcementReceived = false
    var p2pTried = false

    fun diagnose(network: NetworkAvailability, symmetric: Boolean, unreachable: Boolean): ConnectDiagnosis {
        val direct = remoteAttempts.filter { it.mode != TransportPathMode.OVERLAY }
        return when {
            p2pTried -> if (symmetric) ConnectDiagnosis.SYMMETRIC_NAT else ConnectDiagnosis.P2P_FAILED
            unreachable && network.wan && direct.isNotEmpty() && !network.hasGlobalIpv6 &&
                direct.all { it.address is Inet6Address } -> ConnectDiagnosis.PHONE_NO_IPV6
            symmetric && unreachable && direct.isNotEmpty() -> ConnectDiagnosis.SYMMETRIC_NAT
            signalQueried && !signalResponded -> ConnectDiagnosis.SIGNAL_UNREACHABLE
            signalResponded && !announcementReceived -> ConnectDiagnosis.SIGNAL_NO_ANNOUNCEMENT
            unreachable && network.wan && direct.isNotEmpty() -> ConnectDiagnosis.WAN_INBOUND_BLOCKED_OR_OFFLINE
            lanSweepExhausted && network.lan && remoteAttempts.none {
                if (it.mode == TransportPathMode.OVERLAY) network.overlay else network.wan
            } -> ConnectDiagnosis.LAN_NOT_FOUND_ON_SUBNET
            else -> ConnectDiagnosis.NONE
        }
    }
}

internal enum class HostTab(@param:StringRes @get:StringRes val label: Int) {
    SHARES(R.string.shares), FAVORITES(R.string.favorites), TRASH(R.string.trash)
}

internal data class Selection(val entry: Entry, val path: SharePath) {
    fun containsDestination(folder: SharePath?) = entry.directory && folder != null && folder.shareId == path.shareId &&
        (folder.relativePath.equals(path.relativePath, ignoreCase = true) ||
            folder.relativePath.startsWith(path.relativePath + "/", ignoreCase = true))
}
internal data class Destination(val operation: Organize, val folder: SharePath? = null,
                                val children: List<Entry> = emptyList(), val cursor: String? = null)
internal data class Transfer(val name: String, val upload: Boolean, val done: Long = 0, val size: Long = -1,
                             val index: Int = 1, val count: Int = 1)

internal data class LanState(
    val screen: Screen = Screen.COMPUTERS,
    val connection: Connection = Connection.OFFLINE,
    val busy: Boolean = false,
    val message: UiMessage? = null,
    val sas: String? = null,
    val computers: List<Computer> = emptyList(),
    val failedEndpoint: String? = null,
    val failedHost: String? = null,
    val symmetricNatHint: Boolean = false,
    val diagnosis: ConnectDiagnosis = ConnectDiagnosis.NONE,
    val tried: List<TransportPathMode> = emptyList(),
    val handoffHost: String? = null,
    val handoffRemoteOnly: Boolean = false,
    val activeHostId: String? = null,
    val activeEndpoint: String? = null,
    val icePair: String? = null,
    val pathMode: TransportPathMode? = null,
    val lastSyncUtc: Long? = null,
    val diagnostics: Diagnostics? = null,
    val remoteDesktop: RemoteDesktop? = null,
    val remoteDesktopLoading: Boolean = false,
    val remoteDesktopError: UiMessage? = null,
    val remoteSession: RemoteControlSession? = null,
    val remoteQuality: RemoteQuality = RemoteQuality.BALANCED,
    val shares: List<Share> = emptyList(),
    val tab: HostTab = HostTab.SHARES,
    val favorites: List<FavoriteEntity> = emptyList(),
    val trash: List<TrashItem> = emptyList(),
    val transfer: Transfer? = null,
    val collapsed: Boolean = false,
    val selection: Selection? = null,
    val multi: FileSelection? = null,
    val opened: Selection? = null,
    val destination: Destination? = null,
    val query: String? = null,
    val searchOpen: Boolean = false,
    val pages: Int = 1,
    val cursorStale: Boolean = false,
    val share: Share? = null,
    val path: String = "",
    val entries: List<Entry> = emptyList(),
    val nextCursor: String? = null,
    val sortBy: SortBy = SortBy.NAME,
    val sortOrder: SortOrder = SortOrder.ASC,
    val scroll: ScrollMemory = ScrollMemory(),
    val viewMode: ViewMode = ViewMode.LIST,
    val image: Entry? = null
) {
    val available get() = connection == Connection.VERIFIED
    fun canRestore(item: TrashItem) = available && screen == Screen.SHARES && tab == HostTab.TRASH &&
        shares.any { it.id == item.path.shareId && it.recycle }

    val directory get() = SharePath(checkNotNull(share).id, path)
    val empty get() = !busy && available && message == null && nextCursor == null &&
        ((screen == Screen.SHARES && tab == HostTab.SHARES && shares.isEmpty()) || (screen == Screen.FOLDER && entries.isEmpty()))

    fun challenge(code: String): LanState {
        require(screen == Screen.PAIR && code.matches(Regex("[0-9]{6}")))
        return copy(sas = code, busy = true, message = null)
    }

    fun paired(): LanState {
        check(sas != null)
        return copy(sas = null, busy = false, screen = Screen.COMPUTERS, message = UiMessage(R.string.paired))
    }

    fun page(folder: Share, relative: String, result: Page, cursor: String?, query: String? = null): LanState {
        require(available && folder.browse)
        val previous = if (cursor == null) emptyList() else {
            require(share == folder && path == relative && nextCursor == cursor)
            entries
        }
        // Replacing search results mints new grants, so old checkmarks cannot identify the new rows.
        val replacingSearch = cursor == null && query != null
        return copy(screen = Screen.FOLDER, share = folder, path = relative, entries = previous + result.entries,
            pages = if (cursor == null) 1 else pages + 1, query = query, searchOpen = false,
            selection = null, multi = multi.takeIf { share == folder && path == relative && !replacingSearch }, cursorStale = false,
            nextCursor = result.nextCursor, scroll = if (cursor == null) ScrollMemory() else scroll,
            busy = false, message = null)
    }

    fun denied() = copy(busy = false, message = UiMessage(R.string.share_denied),
        entries = emptyList(), nextCursor = null, selection = null, multi = null, destination = null, trash = emptyList())

    /** Keep the last sync time and a safe in-app destination, never an intent or a fallback URL. */
    fun disconnected(reason: Connection, note: UiMessage?) = LanState(
        screen = when {
            reason == Connection.REVOKED -> Screen.COMPUTERS
            screen != Screen.COMPUTERS && screen != Screen.PAIR -> Screen.SHARES
            else -> screen
        },
        computers = computers, lastSyncUtc = lastSyncUtc,
        connection = if (reason == Connection.VERIFIED) Connection.OFFLINE else reason, message = note
    )
}
