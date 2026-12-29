@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.player

import androidx.media3.common.*
import com.google.common.util.concurrent.Futures
import com.google.common.util.concurrent.ListenableFuture

internal const val SKIP_MS = 10_000L

/** The UI, headset and MediaSession all enter via this player. The delegate owns the video surface. */
class UnifiedTimelinePlayer(
    delegate: Player,
    private val onSeek: (Long) -> Unit,
    private val onStop: () -> Unit
) : ForwardingSimpleBasePlayer(delegate) {
    var clock: PlaybackTimelineCoordinator? = null
        set(value) {
            field = value
            refresh()
        }

    fun refresh() = invalidateState()

    fun skip(forward: Boolean) {
        val time = clock ?: return
        if (time.awaitingDuration && forward) return
        val at = time.pending?.target ?: currentPosition
        seekTo((at + if (forward) SKIP_MS else -SKIP_MS).coerceIn(0, time.durationMs))
    }

    override fun getState(): State {
        val raw = super.getState()
        val commands = raw.availableCommands.buildUpon()
            .removeAll(COMMAND_SET_MEDIA_ITEM, COMMAND_CHANGE_MEDIA_ITEMS,
                COMMAND_SET_REPEAT_MODE, COMMAND_SET_SHUFFLE_MODE)
        val time = clock ?: return raw.buildUpon().setAvailableCommands(commands.build()).build()
        val item = MediaItemData.Builder(time)
            .setMediaItem(MediaItem.Builder().setMediaId("pane")
                .setMediaMetadata(MediaMetadata.Builder().setTitle("Pane").build()).build())
            .setTracks(raw.currentTracks)
            .setDurationUs(if (time.awaitingDuration) C.TIME_UNSET else time.durationMs * 1000)
            .setIsSeekable(!time.awaitingDuration)
            .build()
        val builder = raw.buildUpon()
            .setAvailableCommands(commands.addAll(COMMAND_SEEK_IN_CURRENT_MEDIA_ITEM, COMMAND_SEEK_TO_MEDIA_ITEM,
                COMMAND_SEEK_BACK, COMMAND_SEEK_FORWARD).build())
            .setSeekBackIncrementMs(SKIP_MS).setSeekForwardIncrementMs(SKIP_MS)
            .setPlaylist(listOf(item)).setCurrentMediaItemIndex(0)
            .setContentPositionMs { time.originalPosition(raw.contentPositionMsSupplier.get()) }
            .setContentBufferedPositionMs { time.originalPosition(raw.contentBufferedPositionMsSupplier.get()) }
        if (raw.hasPositionDiscontinuity) {
            builder.setPositionDiscontinuity(raw.positionDiscontinuityReason, time.originalPosition(raw.discontinuityPositionMs))
        }
        if (time.pending != null) builder.setPlayerError(null).setPlaybackState(STATE_BUFFERING)
        return builder.build()
    }

    override fun handleSeek(mediaItemIndex: Int, positionMs: Long, seekCommand: Int): ListenableFuture<*> {
        clock?.let {
            val position = if (positionMs == C.TIME_UNSET) 0L else positionMs
            onSeek(position.coerceIn(0, it.durationMs))
        }
        return Futures.immediateVoidFuture()
    }

    override fun handleStop(): ListenableFuture<*> {
        onStop()
        return Futures.immediateVoidFuture()
    }
}
