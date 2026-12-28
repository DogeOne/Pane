package dev.pane.app.ui

import com.google.gson.JsonObject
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

internal enum class Screen { COMPUTERS, PAIR, SHARES, FOLDER, PLAYER }
internal enum class Connection(val label: String) {
    VERIFIED("LAN Verified"), CHECKING("Paused · Network change"), UNVERIFIED("Paused · Unverified"),
    PROXY("Paused · Proxy risk"), PERMISSION("Paused · Permission missing"),
    OFFLINE("Offline"), REVOKED("Revoked");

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
    val message: String? = null,
    val sas: String? = null,
    val computers: List<Computer> = emptyList(),
    val lastSyncUtc: Long? = null,
    val diagnostics: Diagnostics? = null,
    val shares: List<Share> = emptyList(),
    val share: Share? = null,
    val path: String = "",
    val entries: List<Entry> = emptyList(),
    val nextCursor: String? = null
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
        return copy(sas = null, busy = false, screen = Screen.COMPUTERS, message = "Paired. Select Connect to browse.")
    }

    fun page(folder: Share, relative: String, result: Page, cursor: String?): LanState {
        require(available && folder.browse)
        val previous = if (cursor == null) emptyList() else {
            require(share == folder && path == relative && nextCursor == cursor)
            entries
        }
        return copy(screen = Screen.FOLDER, share = folder, path = relative, entries = previous + result.entries,
            nextCursor = result.nextCursor, busy = false, message = null)
    }

    fun denied() = copy(busy = false, message = "Permission denied. Check the share grants on the PC.",
        entries = emptyList(), nextCursor = null)

    /** Keep the last sync time and a safe in-app destination, never an intent or a fallback URL. */
    fun disconnected(reason: Connection, note: String?) = LanState(
        screen = when {
            reason == Connection.REVOKED -> Screen.COMPUTERS
            screen == Screen.PLAYER || screen == Screen.FOLDER -> Screen.SHARES
            else -> screen
        },
        computers = computers, lastSyncUtc = lastSyncUtc, connection = reason, message = note
    )
}
