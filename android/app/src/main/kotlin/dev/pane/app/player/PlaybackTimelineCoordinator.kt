package dev.pane.app.player

import dev.pane.app.api.*

enum class Mode { ORIGINAL, TRANSCODE_FMP4, TRANSCODE_HLS }

/** Main thread only. All targets and available bounds are original PTS in milliseconds. */
class PlaybackTimelineCoordinator(duration: Long) {
    var durationMs = duration
        private set
    var awaitingDuration = false
        private set
    init { require(durationMs in 1..9007199254740991L) }

    companion object {
        // No invented duration goes to MediaSession or to the wire. This upper bound only
        // allows the ORIGINAL clock to advance before an extractor publishes a duration.
        fun streamingAudio() = PlaybackTimelineCoordinator(9007199254740991L).apply { awaitingDuration = true }
    }

    fun nativeDuration(duration: Long) {
        if (mode != Mode.ORIGINAL || duration !in 1..9007199254740991L) return
        awaitingDuration = false
        durationMs = duration
        window = Timeline(duration, 0, 0, duration, 0)
    }

    var mode = Mode.ORIGINAL
        private set
    var quality = Quality.ORIGINAL
        private set
    var sessionId: String? = null
        private set
    var window = Timeline(durationMs, 0, 0, durationMs, 0)
        private set
    var baseMs = 0L
        private set
    var pending: Start? = null
        private set
    private var generation = 0L

    data class Start(val generation: Long, val target: Long, val quality: Quality, val hls: Boolean,
                     val previousSession: String?)

    fun originalPosition(local: Long): Long = pending?.target ?: (baseMs + local.coerceIn(0, durationMs - baseMs))

    fun contains(target: Long) = pending == null && target >= window.start &&
        (target < window.end || target == durationMs && window.end == durationMs)

    /** null means the current stream can service this seek directly. */
    fun seek(position: Long): Start? {
        val target = position.coerceIn(0, durationMs)
        return if (contains(target)) null else restart(target, quality, mode == Mode.TRANSCODE_HLS)
    }

    fun restart(position: Long, next: Quality, hls: Boolean = false): Start {
        val request = Start(++generation, position.coerceIn(0, durationMs), next, hls, sessionId)
        pending = request
        sessionId = null
        quality = next
        mode = when {
            next == Quality.ORIGINAL -> Mode.ORIGINAL
            hls -> Mode.TRANSCODE_HLS
            else -> Mode.TRANSCODE_FMP4
        }
        return request
    }

    fun install(request: Start, delivery: Delivery?): Boolean {
        if (pending != request) return false
        require((mode == Mode.ORIGINAL) == (delivery == null))
        require((mode == Mode.TRANSCODE_HLS) == (delivery is Playlist))
        require(delivery == null || delivery.timeline.duration == durationMs)
        require(delivery == null || delivery.timeline.start == minOf(request.target, durationMs - 1))
        window = delivery?.timeline ?: Timeline(durationMs, request.target, 0, durationMs, 0)
        sessionId = delivery?.sessionId
        baseMs = window.start
        pending = null
        return true
    }

    fun update(session: String, available: Timeline) {
        if (session != sessionId || available.duration != durationMs) return
        window = available
        if (mode == Mode.TRANSCODE_HLS) baseMs = available.start
    }
}
