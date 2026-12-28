package dev.pane.app.ui

import androidx.annotation.StringRes
import com.google.gson.JsonObject
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.data.FavoriteEntity
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.protocol.*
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
    INSTALL(R.string.install_apk),
    AGENT_SESSION(R.string.agent_session)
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
            DirectPathState.VERIFIED_WAN_IPV4, DirectPathState.VERIFIED_OVERLAY -> VERIFIED
            DirectPathState.PAUSED_NETWORK_CHANGE -> CHECKING
            DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE -> UNVERIFIED
            DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK -> PROXY
            DirectPathState.PAUSED_LAN_PERMISSION_MISSING -> PERMISSION
            DirectPathState.OFFLINE -> OFFLINE
        }
    }
}

internal data class Computer(val id: String, val name: String, val revoked: Boolean)

internal enum class HostTab(@param:StringRes @get:StringRes val label: Int) {
    SHARES(R.string.shares), FAVORITES(R.string.favorites), TRASH(R.string.trash), AGENTS(R.string.agents)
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

internal data class QueuedPrompt(val text: String, val key: String = java.util.UUID.randomUUID().toString(),
                                 val attempted: Boolean = false, val waitAfter: Instant? = null)

internal data class LanState(
    val screen: Screen = Screen.COMPUTERS,
    val connection: Connection = Connection.OFFLINE,
    val busy: Boolean = false,
    val message: UiMessage? = null,
    val sas: String? = null,
    val computers: List<Computer> = emptyList(),
    val failedEndpoint: String? = null,
    val failedHost: String? = null,
    val tried: List<TransportPathMode> = emptyList(),
    val handoffHost: String? = null,
    val handoffRemoteOnly: Boolean = false,
    val activeEndpoint: String? = null,
    val pathMode: TransportPathMode? = null,
    val lastSyncUtc: Long? = null,
    val diagnostics: Diagnostics? = null,
    val shares: List<Share> = emptyList(),
    val tab: HostTab = HostTab.SHARES,
    val favorites: List<FavoriteEntity> = emptyList(),
    val trash: List<TrashItem> = emptyList(),
    val agents: AgentsOverview? = null,
    val agentDetail: AgentDetail? = null,
    val agentLive: Boolean = false,
    val agentQueues: Map<String, List<QueuedPrompt>> = emptyMap(),
    val alerts: AgentFeed = AgentFeed(),
    val transfer: Transfer? = null,
    val collapsed: Boolean = false,
    val selection: Selection? = null,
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
    val agentsVisible get() = available && tab == HostTab.AGENTS && screen == Screen.SHARES
    val queuedPrompts get() = agentQueues[agentDetail?.session?.sessionId].orEmpty()
    fun withQueue(id: String, queue: List<QueuedPrompt>) =
        copy(agentQueues = if (queue.isEmpty()) agentQueues - id else agentQueues + (id to queue))
    val approvals get() = when {
        agentsVisible -> agents?.pendingApprovals
        screen == Screen.AGENT_SESSION && available -> agentDetail?.pendingApprovals
        else -> null
    }.orEmpty()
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

    fun page(folder: Share, relative: String, result: Page, cursor: String?): LanState {
        require(available && folder.browse)
        val previous = if (cursor == null) emptyList() else {
            require(share == folder && path == relative && nextCursor == cursor)
            entries
        }
        return copy(screen = Screen.FOLDER, share = folder, path = relative, entries = previous + result.entries,
            pages = if (cursor == null) 1 else pages + 1, query = null, searchOpen = false,
            selection = null, cursorStale = false,
            nextCursor = result.nextCursor, scroll = if (cursor == null) ScrollMemory() else scroll,
            busy = false, message = null)
    }

    fun denied() = copy(busy = false, message = UiMessage(R.string.share_denied),
        entries = emptyList(), nextCursor = null, selection = null, destination = null, trash = emptyList())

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
