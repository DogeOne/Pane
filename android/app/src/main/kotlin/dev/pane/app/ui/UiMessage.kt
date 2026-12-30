package dev.pane.app.ui

import android.content.Context
import androidx.annotation.StringRes
import dev.pane.app.R
import dev.pane.app.api.Quality
import dev.pane.app.lan.LanPermission
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.netguard.DirectPathState

/** Keep unresolved resources in retained state so banners follow configuration changes. */
internal data class UiMessage(@param:StringRes @get:StringRes val id: Int, val httpStatus: Int? = null,
                              val batch: BatchResult? = null) {
    fun resolve(context: Context): String =
        when {
            batch != null -> context.getString(id, batch.succeeded, batch.failed, batch.uncertain)
            httpStatus != null -> context.getString(id, httpStatus)
            else -> context.getString(id)
        }
}

@get:StringRes
internal val LanPermission.guidanceRes: Int
    get() = when (this) {
        LanPermission.NOT_REQUIRED -> R.string.lan_not_required
        LanPermission.UNKNOWN -> R.string.lan_unknown
        LanPermission.PROMPT_REQUIRED -> R.string.lan_prompt_required
        LanPermission.GRANTED -> R.string.lan_granted
        LanPermission.DENIED -> R.string.lan_denied
        LanPermission.PERMANENTLY_DENIED -> R.string.lan_permanently_denied
        LanPermission.REVOKED_AT_RUNTIME -> R.string.lan_revoked_at_runtime
        LanPermission.SYSTEM_PICKER_GRANTED -> R.string.lan_system_picker_granted
    }

@get:StringRes
internal val DirectPathState.diagnosticRes: Int
    get() = when (this) {
        DirectPathState.VERIFIED_LAN -> R.string.path_verified_lan
        DirectPathState.VERIFIED_WAN_IPV6 -> R.string.direct_ipv6
        DirectPathState.VERIFIED_WAN_IPV4 -> R.string.direct_ipv4
        DirectPathState.VERIFIED_OVERLAY -> R.string.direct_overlay
        DirectPathState.VERIFIED_P2P -> R.string.direct_p2p
        DirectPathState.PAUSED_NETWORK_CHANGE -> R.string.path_paused_network_change
        DirectPathState.PAUSED_INSUFFICIENT_EVIDENCE -> R.string.path_paused_insufficient_evidence
        DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK -> R.string.path_paused_proxy_or_redirect_risk
        DirectPathState.PAUSED_LAN_PERMISSION_MISSING -> R.string.path_paused_lan_permission_missing
        DirectPathState.OFFLINE -> R.string.path_offline
    }

@get:StringRes
internal val TransportPathMode.labelRes get() = when (this) {
    TransportPathMode.LAN -> R.string.direct_lan
    TransportPathMode.WAN_IPV6 -> R.string.direct_ipv6
    TransportPathMode.WAN_IPV4 -> R.string.direct_ipv4
    TransportPathMode.OVERLAY -> R.string.direct_overlay
    TransportPathMode.P2P_DIRECT -> R.string.direct_p2p
}

@get:StringRes
internal val Quality.labelRes: Int
    get() = when (this) {
        Quality.ORIGINAL -> R.string.quality_original
        Quality.AUTO -> R.string.quality_auto
        Quality.FULL_HD -> R.string.quality_full_hd
        Quality.HD -> R.string.quality_hd
        Quality.SD -> R.string.quality_sd
    }
