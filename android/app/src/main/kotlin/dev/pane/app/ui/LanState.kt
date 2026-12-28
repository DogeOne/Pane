package dev.pane.app.ui

import androidx.annotation.StringRes
import com.google.gson.JsonObject
import dev.pane.app.R
import dev.pane.app.api.*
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
    FOLDER(R.string.files), PLAYER(R.string.player), IMAGE(R.string.image_viewer)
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
            DirectPathState.VERIFIED_LAN -> VERIFIED
            DirectPathState.PAUSED_NETWORK_CHANGE -> CHECKING
            DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE -> UNVERIFIED
            DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK -> PROXY
            DirectPathState.PAUSED_LAN_PERMISSION_MISSING -> PERMISSION
            DirectPathState.OFFLINE -> OFFLINE
        }
    }
}

internal data class Computer(val id: String, val name: String, val revoked: Boolean)

internal data class LanState(
    val screen: Screen = Screen.COMPUTERS,
    val connection: Connection = Connection.OFFLINE,
    val busy: Boolean = false,
    val message: UiMessage? = null,
    val sas: String? = null,
    val computers: List<Computer> = emptyList(),
    val lastSyncUtc: Long? = null,
    val diagnostics: Diagnostics? = null,
    val shares: List<Share> = emptyList(),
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
    val empty get() = !busy && available && message == null && nextCursor == null &&
        ((screen == Screen.SHARES && shares.isEmpty()) || (screen == Screen.FOLDER && entries.isEmpty()))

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
            nextCursor = result.nextCursor, scroll = if (cursor == null) ScrollMemory() else scroll,
            busy = false, message = null)
    }

    fun denied() = copy(busy = false, message = UiMessage(R.string.share_denied),
        entries = emptyList(), nextCursor = null)

    /** Keep the last sync time and a safe in-app destination, never an intent or a fallback URL. */
    fun disconnected(reason: Connection, note: UiMessage?) = LanState(
        screen = when {
            reason == Connection.REVOKED -> Screen.COMPUTERS
            screen == Screen.PLAYER || screen == Screen.IMAGE || screen == Screen.FOLDER -> Screen.SHARES
            else -> screen
        },
        computers = computers, lastSyncUtc = lastSyncUtc, connection = reason, message = note
    )
}
