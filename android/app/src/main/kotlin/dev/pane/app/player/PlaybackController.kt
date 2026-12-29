@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.player

import android.content.Context
import android.os.SystemClock
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.media3.common.AudioAttributes
import androidx.media3.common.C
import androidx.media3.common.PlaybackException
import androidx.media3.common.Player
import androidx.media3.common.TrackSelectionOverride
import androidx.media3.common.Tracks
import androidx.media3.common.util.Util
import androidx.media3.exoplayer.DefaultLoadControl
import androidx.media3.exoplayer.ExoPlayer
import dev.pane.app.api.*
import dev.pane.app.transport.HostKeyChangedException
import dev.pane.app.transport.MediaCall
import dev.pane.app.transport.withCall
import kotlinx.coroutines.*
import java.io.IOException
import java.time.Instant
import java.util.concurrent.atomic.AtomicBoolean

internal enum class PlaybackCloseReason {
    VOLUNTARY_CLOSE, MEDIA_INVALIDATED, CONNECTION_LOST, HOST_KEY_CHANGED, ACCESS_DENIED, UNAVAILABLE
}

internal data class PlaybackRequest(
    val movie: Movie, val resume: Long, val progress: ResumeProgress,
    val connect: ((Long) -> Unit) -> PaneLanApi,
    val routeValid: () -> Boolean = { true },
    val audioQueue: List<Movie> = emptyList(),
    val finished: (PlaybackCloseReason) -> Unit
)

internal enum class SleepTimer(val minutes: Int = 0) {
    OFF, FIFTEEN(15), THIRTY(30), SIXTY(60), END_OF_ITEM
}

// Container track numbers in Format.id are not ffprobe stream indices. Progressive
// extractors expose streams in file order, but can omit unsupported streams.
internal fun nativeAudioOverride(tracks: Tracks, audio: List<Track>, id: String): TrackSelectionOverride? {
    val ordinal = audio.indexOfFirst { it.id == id }
    if (ordinal < 0) return null
    val candidates = tracks.groups.filter { it.type == C.TRACK_TYPE_AUDIO }.flatMap { group ->
        (0 until group.length).map { group to it }
    }
    fun language(code: String?) = code?.let { Util.normalizeLanguageCode(it) }?.takeUnless { it == "und" }
    val wanted = language(audio[ordinal].language)
    val matching = candidates.filter { (group, index) -> language(group.getTrackFormat(index).language) == wanted }
    val (group, index) = when {
        wanted != null && matching.size == 1 && audio.count { language(it.language) == wanted } == 1 -> matching.single()
        candidates.size == audio.size && candidates[ordinal] in matching -> candidates[ordinal]
        else -> return null
    }
    if (!group.isTrackSupported(index)) return null
    return TrackSelectionOverride(group.mediaTrackGroup, index)
}

private suspend fun PaneLanApi.playbackEntry(movie: Movie): Entry {
    val entry = withCall { stat(movie.share, movie.path, it) }
    if (entry.directory || entry.version != movie.version || entry.name != movie.path.substringAfterLast('/')) throw MediaVersionMismatchException()
    return entry
}

internal fun renewalDue(grant: GrantRenewal, elapsed: Long, wall: Instant, ended: Boolean,
                        position: Long, duration: Long) =
    !ended && position < duration && grant.due(elapsed, wall)

internal fun startDelayMs(timed: Boolean) = if (timed) 0L else 100L

/** Service-owned. Only the loader, grant acquisition and persistence use worker threads. */
internal class PlaybackController(context: Context) : Player.Listener {
    private val main = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private val work = SupervisorJob()
    private val io = CoroutineScope(work + Dispatchers.IO)
    private val saves = ProgressWriter(io)
    private var warming: Job? = null
    private val exo = ExoPlayer.Builder(context)
        .setAudioAttributes(AudioAttributes.DEFAULT, true)
        .setSeekBackIncrementMs(SKIP_MS)
        .setSeekForwardIncrementMs(SKIP_MS)
        .setHandleAudioBecomingNoisy(true)
        .setWakeMode(C.WAKE_MODE_NETWORK)
        .setLoadControl(DefaultLoadControl.Builder().setBufferDurationsMs(5_000, 15_000, 750, 1_500)
            .setBackBuffer(10_000, true).build())
        .build()
    val player = UnifiedTimelinePlayer(exo, ::seek) { finish() }
    private var current by mutableStateOf<PlaybackRequest?>(null)
    val movie get() = current?.movie
    val queueSize get() = current?.audioQueue?.size ?: 0
    val queueIndex get() = current?.let { it.audioQueue.indexOf(it.movie) } ?: -1
    var sleepTimer by mutableStateOf(SleepTimer.OFF)
        private set
    var sleepRemainingMs by mutableLongStateOf(0L)
        private set
    private var sleepDeadline = 0L
    private var sleepJob: Job? = null
    private var opening: Job? = null
    private var starting: Pair<PaneLanApi, MediaCall>? = null
    private var loads: MediaLoads? = null
    private var heartbeat: Job? = null
    private var cleanup: Job? = null
    var selectedAudioTrackId by mutableStateOf("default")
        private set
    var selectedSubtitleTrackId by mutableStateOf("none")
        private set
    var activeSubtitleCues by mutableStateOf(emptyList<SubtitleCue>())
        private set
    var subtitleUnavailable by mutableStateOf(false)
        private set
    private var subtitleLoad: Job? = null
    private var discovery: Job? = null
    private var externalTracks by mutableStateOf<List<Track>?>(null)
    val subtitleTracks get() = movie?.subtitleTracks.orEmpty() + externalTracks.orEmpty()
    private var restoreOriginal = false
    private val bitmapId get() = movie?.subtitleTracks?.firstOrNull {
        it.id == selectedSubtitleTrackId && it.subtitleKind == "bitmap"
    }?.id

    init {
        // Only our WebVTT overlay or the server burn-in should render subtitles.
        exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon()
            .setTrackTypeDisabled(C.TRACK_TYPE_TEXT, true).build()
        exo.addListener(this)
        main.launch {
            while (isActive) {
                delay(5_000)
                val time = player.clock ?: continue
                val ended = player.playbackState == Player.STATE_ENDED
                if (!ended) checkpoint()
                val media = loads ?: continue
                val playhead = player.currentPosition
                if (renewalDue(media.renewal, SystemClock.elapsedRealtime(), Instant.now(), ended,
                        playhead, time.durationMs)) {
                    if (warming?.isActive != true) warm(media, time)
                    continue
                }
                // A slow diagnostics call must not block the next grant renewal check.
                if (ended || playhead >= time.durationMs || heartbeat?.isActive == true) continue
                val session = time.sessionId
                val report = time.window.copy(position = playhead)
                heartbeat = launch {
                    try {
                        withCall { media.api.diagnostics(it) }
                        if (session != null && playhead in report.start until report.end)
                            withCall { media.api.reportPosition(session, report, it) }
                    } catch (e: Exception) {
                        if (loads === media && isActive) failed(e)
                    }
                }
            }
        }
    }

    fun play(request: PlaybackRequest) {
        finish()
        // The service reuses ExoPlayer across media. A muted video must not silence a new song.
        if (request.movie.audioOnly) exo.volume = 1f
        playItem(request)
    }

    private fun playItem(request: PlaybackRequest) {
        current = request
        val time = if (request.movie.audioOnly) PlaybackTimelineCoordinator.streamingAudio()
            else PlaybackTimelineCoordinator(request.movie.duration)
        player.clock = time
        exo.playWhenReady = true
        start(time.restart(request.resume, Quality.ORIGINAL))
    }

    fun moveAudio(delta: Int) {
        val request = current ?: return
        val index = queueIndex
        if (!request.movie.audioOnly || index < 0 || (delta != -1 && delta != 1)) return
        val next = request.audioQueue.getOrNull(index + delta) ?: return
        // Reuse only the route and service binding. acquire() verifies this sibling's path and version.
        playItem(request.copy(movie = next, resume = 0))
    }

    fun setTimer(timer: SleepTimer) {
        sleepJob?.cancel()
        sleepJob = null
        sleepTimer = timer
        sleepRemainingMs = timer.minutes * 60_000L
        if (timer.minutes == 0) return
        sleepDeadline = SystemClock.elapsedRealtime() + sleepRemainingMs
        sleepJob = main.launch {
            while (sleepRemainingMs > 0) {
                delay(minOf(1_000L, sleepRemainingMs))
                sleepRemainingMs = (sleepDeadline - SystemClock.elapsedRealtime()).coerceAtLeast(0)
            }
            pauseForSleep()
        }
    }

    private fun pauseForSleep() {
        setTimer(SleepTimer.OFF)
        exo.pause()
    }

    fun checkpoint(completed: Boolean = player.playbackState == Player.STATE_ENDED) {
        val request = current ?: return
        if (request.movie.audioOnly) return
        val at = if (completed) request.movie.duration else player.currentPosition
        saves.submit(request.progress, at) { error ->
            if (error is MediaVersionMismatchException || error is HostKeyChangedException)
                main.launch { if (current === request) failed(error) }
        }
    }

    override fun onTimelineChanged(timeline: androidx.media3.common.Timeline, reason: Int) {
        if (movie?.audioOnly == true && exo.duration > 0) {
            player.clock?.nativeDuration(exo.duration)
            player.refresh()
        }
    }

    fun quality(quality: Quality) {
        if (movie?.audioOnly == true) return
        val time = player.clock ?: return
        restoreOriginal = false
        if (quality == Quality.ORIGINAL && bitmapId != null) selectedSubtitleTrackId = "none"
        if (time.quality != quality) start(time.restart(player.currentPosition, quality))
    }

    private fun restartTracks(time: PlaybackTimelineCoordinator, quality: Quality = time.quality) {
        start(time.restart(player.currentPosition, quality, hls = time.mode == Mode.TRANSCODE_HLS && quality != Quality.ORIGINAL))
    }

    fun selectAudioTrack(trackId: String) {
        val time = player.clock ?: return
        val audio = movie?.audioTracks ?: return
        if (trackId == selectedAudioTrackId || (trackId != "default" && audio.none { it.id == trackId })) return
        selectedAudioTrackId = trackId
        if (time.mode == Mode.ORIGINAL) applyOriginalAudio(time, exo.currentTracks)
        else restartTracks(time)
    }

    private fun applyOriginalAudio(time: PlaybackTimelineCoordinator, tracks: Tracks) {
        val builder = exo.trackSelectionParameters.buildUpon().clearOverridesOfType(C.TRACK_TYPE_AUDIO)
        if (selectedAudioTrackId != "default") {
            val override = nativeAudioOverride(tracks, movie?.audioTracks ?: return, selectedAudioTrackId)
                ?: return restartTracks(time, Quality.AUTO)
            builder.setOverrideForType(override)
        }
        exo.trackSelectionParameters = builder.build()
    }

    override fun onTracksChanged(tracks: Tracks) {
        val time = player.clock ?: return
        // Reapply the selection after a new grant or a switch back to Original.
        if (time.mode == Mode.ORIGINAL && time.pending == null && tracks.groups.isNotEmpty() &&
            selectedAudioTrackId != "default") applyOriginalAudio(time, tracks)
    }

    fun selectSubtitleTrack(trackId: String) {
        val request = current ?: return
        val time = player.clock ?: return
        if (trackId == selectedSubtitleTrackId) return
        val track = subtitleTracks.find { it.id == trackId }
        if (trackId != "none" && track == null) return
        val burning = bitmapId != null
        clearSubtitles()
        selectedSubtitleTrackId = trackId
        if (track?.subtitleKind == "bitmap") {
            if (time.quality == Quality.ORIGINAL) restoreOriginal = true
            restartTracks(time, if (restoreOriginal) Quality.FULL_HD else time.quality)
            return
        }
        if (burning) {
            restartTracks(time, if (restoreOriginal) Quality.ORIGINAL else time.quality)
            restoreOriginal = false
        }
        if (track != null) loadSubtitles(request, track)
    }

    private fun clearSubtitles() {
        subtitleLoad?.cancel()
        subtitleLoad = null
        activeSubtitleCues = emptyList()
        selectedSubtitleTrackId = "none"
        subtitleUnavailable = false
    }

    private fun Exception.rejectsPlaybackRoute() = this is HostKeyChangedException ||
        this is LanFailure && (status == 401 || status == 403 && !denied)

    private fun discoverSidecars(media: MediaLoads, entry: Entry) {
        if (movie?.audioOnly != false || externalTracks != null) return
        discovery = main.launch {
            externalTracks = try {
                withCall { media.api.sidecars(entry.fileId, entry.version, it) }.map {
                    Track(-1, "subtitle", it.format, it.language, "text", it)
                }
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (!isActive || loads !== media) return@launch
                if (e.rejectsPlaybackRoute()) {
                    failed(e)
                    return@launch
                }
                emptyList()
            }
        }
    }

    private fun loadSubtitles(request: PlaybackRequest, track: Track) {
        subtitleLoad = main.launch {
            try {
                // A separate short-lived grant survives playback restarts. withCall
                // cancels the actual HTTP/2 stream when the user switches or closes.
                val vtt = withContext(Dispatchers.IO) {
                    request.connect {}.use { client ->
                        val entry = client.playbackEntry(request.movie)
                        val sidecar = track.sidecar
                        val text = if (sidecar == null) {
                            withCall { client.subtitle(entry.fileId, entry.version, track.id, it) }
                        } else {
                            // File IDs expire and belong to their granting connection. Re-resolve by
                            // name and version before loading on this independent subtitle connection.
                            val fresh = withCall { client.sidecars(entry.fileId, entry.version, it) }.single {
                                it.name == sidecar.name && it.version == sidecar.version
                            }
                            withCall { client.sidecarVtt(fresh, it) }
                        }
                        if (client.mediaRevision != 0L) throw MediaVersionMismatchException()
                        text
                    }
                }
                activeSubtitleCues = withContext(Dispatchers.Default) { WebVttParser.parse(vtt) }
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (!isActive || current !== request) return@launch
                if (e.rejectsPlaybackRoute() ||
                    track.sidecar == null && (e is MediaVersionMismatchException || e is LanFailure && e.denied)) {
                    failed(e)
                } else {
                    selectedSubtitleTrackId = "none"
                    subtitleUnavailable = true
                }
            }
        }
    }

    private fun seek(target: Long) {
        val time = player.clock ?: return
        if (player.playbackState == Player.STATE_ENDED &&
            loads?.renewal?.due(SystemClock.elapsedRealtime(), Instant.now()) == true) {
            return start(time.restart(target, time.quality, time.mode == Mode.TRANSCODE_HLS), timed = true)
        }
        val change = time.seek(target)
        if (change != null) {
            start(change)
        } else {
            // Sequential pulls remain necessary after a rewind. Cancelling one would kill that session.
            if (time.mode != Mode.TRANSCODE_FMP4) loads?.cancelRead()
            exo.seekTo(target - time.baseMs)
            player.refresh()
        }
    }

    private fun retire(session: String?) {
        discovery?.cancel()
        discovery = null
        warming?.cancel()
        warming = null
        heartbeat?.cancel()
        heartbeat = null
        val pending = opening
        pending?.cancel()
        opening = null
        starting?.let { (api, call) -> api.cancel(call) }
        starting = null
        val old = loads
        loads = null
        old?.close()
        val previous = cleanup
        cleanup = io.launch {
            previous?.join()
            pending?.join()
            old?.api?.use {
                it.flushCancellation()
                if (session != null) runCatching { withCall { call -> it.stopPlayback(session, call) } }
            }
        }
    }

    private data class Grant(val api: PaneLanApi, val entry: Entry, val renewal: GrantRenewal)

    private suspend fun acquire(request: PlaybackRequest, prewarm: Boolean = false): Grant {
        check(request.routeValid())
        var opened: PaneLanApi? = null
        try {
            return withContext(Dispatchers.IO) {
                val seen = AtomicBoolean()
                val client = request.connect {
                    if (seen.getAndSet(true)) main.launch {
                        if (current === request && (loads?.api === opened || starting?.first === opened)) changed()
                    }
                }.also { opened = it }
                val started = SystemClock.elapsedRealtime()
                val entry = if (prewarm) {
                    // Leave room for a cold restart within the grant's 15-second margin.
                    withTimeoutOrNull(8_000L) { client.playbackEntry(request.movie) }
                        ?: throw IOException("Playback grant renewal timed out")
                } else client.playbackEntry(request.movie)
                client.requireActive()
                if (client.mediaRevision != 0L) throw MediaVersionMismatchException()
                Grant(client, entry, GrantRenewal(started, entry.expiresAt))
            }
        } catch (e: Exception) {
            withContext(NonCancellable + Dispatchers.IO) { opened?.close() }
            throw e
        }
    }

    // Keep the current source and pin live during TLS and stat. Only the handoff changes
    // the timeline, so a pause or an in-window seek during acquisition is preserved.
    private fun warm(old: MediaLoads, time: PlaybackTimelineCoordinator) {
        val request = current ?: return
        warming = main.launch {
            var grant: Grant? = null
            try {
                grant = acquire(request, prewarm = true)
                if (current !== request || loads !== old || time.pending != null) return@launch
                check(request.routeValid())
                old.verify()
                grant.api.requireActive()
                val target = player.currentPosition
                if (player.playbackState == Player.STATE_ENDED || target >= time.durationMs) return@launch
                warming = null
                val plan = time.restart(target, time.quality, time.mode == Mode.TRANSCODE_HLS)
                start(plan, timed = true, prepared = grant)
                grant = null
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (!isActive || current !== request || loads !== old) return@launch
                warming = null
                when {
                    e is HostKeyChangedException || e is MediaVersionMismatchException ||
                        e is LanFailure && e.unauthorized() || !request.routeValid() -> failed(e)
                    player.playbackState != Player.STATE_ENDED && player.currentPosition < time.durationMs ->
                        start(time.restart(player.currentPosition, time.quality, time.mode == Mode.TRANSCODE_HLS),
                            timed = true)
                }
            } finally {
                withContext(NonCancellable + Dispatchers.IO) { grant?.api?.close() }
            }
        }
    }

    private fun start(plan: PlaybackTimelineCoordinator.Start, timed: Boolean = false, prepared: Grant? = null) {
        val request = current ?: return
        val time = player.clock ?: return
        val audio = selectedAudioTrackId
        val burn = bitmapId ?: "none"
        retire(plan.previousSession)
        exo.stop()
        exo.clearMediaItems()
        exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon()
            .clearOverridesOfType(C.TRACK_TYPE_AUDIO).build()
        player.refresh()
        opening = main.launch {
            var api: PaneLanApi? = prepared?.api
            var delivery: Delivery? = null
            var installed = false
            try {
                delay(startDelayMs(timed))
                if (!timed) cleanup?.join()
                val (client, entry, renewal) = prepared ?: acquire(request)
                api = client
                check(request.routeValid())
                val call = MediaCall()
                starting = client to call
                val movie = request.movie
                withContext(Dispatchers.IO) {
                    if (plan.quality != Quality.ORIGINAL) {
                        // The daemon accepts a start strictly before EOF.
                        val at = minOf(plan.target, movie.duration - 1)
                        delivery = client.startPlayback(StartRequest(entry.fileId, entry.version, at, plan.quality,
                            plan.hls, audioTrack = audio, subtitleTrack = burn), call)
                    }
                    client.requireActive()
                    if (client.mediaRevision != 0L) throw MediaVersionMismatchException()
                }
                check(request.routeValid())
                if (current !== request || !time.install(plan, delivery)) return@launch
                starting = null
                val media = MediaLoads(client, renewal) {
                    main.launch { if (loads?.api === client) changed() }
                }
                loads = media
                installed = true
                discoverSidecars(media, entry)
                val session = time.sessionId
                val update: (Timeline) -> Unit = { window ->
                    main.launch {
                        if (loads === media && session != null) {
                            time.update(session, window)
                            player.refresh()
                        }
                    }
                }
                val source = when (val first = delivery) {
                    null -> media.original(entry, movie.audioOnly)
                    is Fragment -> FragmentWindow(first, media, update).mediaSource()
                    is Playlist -> ReadyHls(first, media, update).mediaSource()
                }
                exo.setMediaSource(source, plan.target - time.baseMs)
                exo.prepare()
                player.refresh()
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (current !== request || !isActive) return@launch
                if (e is LanFailure && e.status in setOf(413, 422, 500) && !plan.hls && plan.quality != Quality.ORIGINAL)
                    start(time.restart(plan.target, plan.quality, hls = true))
                else if (prepared != null && request.routeValid() && e is IOException &&
                    e !is MediaVersionMismatchException &&
                    !(e is LanFailure && e.unauthorized())) {
                    start(time.restart(plan.target, plan.quality, plan.hls), timed = true)
                } else failed(e)
            } finally {
                val opened = api
                if (opened != null && !installed) {
                    withContext(NonCancellable + Dispatchers.IO) {
                        opened.use {
                            it.flushCancellation()
                            delivery?.let { d -> runCatching { withCall { call -> it.stopPlayback(d.sessionId, call) } } }
                        }
                    }
                }
            }
        }
    }

    override fun onPlayerError(error: PlaybackException) {
        val time = player.clock ?: return
        if (time.pending != null) return
        val causes = generateSequence<Throwable>(error) { it.cause }.toList()
        if (causes.any { it is HostKeyChangedException }) return finish(PlaybackCloseReason.HOST_KEY_CHANGED)
        if (causes.any { it is MediaVersionMismatchException }) return changed()
        val failure = causes.filterIsInstance<LanFailure>().firstOrNull()
        if (failure != null && failure.unauthorized()) return failed(failure)
        // Media3 also wraps parser failures in IOException. Preserve format fallback for those.
        if (failure == null && error.errorCode in 2000..2999 && causes.any { it is IOException })
            return finish(PlaybackCloseReason.CONNECTION_LOST)
        val position = player.currentPosition
        when {
            movie?.audioOnly == true -> finish(PlaybackCloseReason.UNAVAILABLE)
            time.mode == Mode.ORIGINAL && error.errorCode in 3000..4999 ->
                start(time.restart(position, Quality.HD))
            time.mode == Mode.TRANSCODE_FMP4 -> start(time.restart(position, time.quality, hls = true))
            else -> finish(PlaybackCloseReason.UNAVAILABLE)
        }
    }

    override fun onPlayWhenReadyChanged(playWhenReady: Boolean, reason: Int) {
        if (!playWhenReady) checkpoint()
    }

    override fun onPlaybackStateChanged(playbackState: Int) {
        if (playbackState != Player.STATE_ENDED || current == null) return
        checkpoint(completed = true)
        if (sleepTimer == SleepTimer.END_OF_ITEM ||
            sleepTimer.minutes > 0 && SystemClock.elapsedRealtime() >= sleepDeadline) {
            pauseForSleep()
        } else if (movie?.audioOnly == true && exo.playWhenReady) {
            if (queueIndex >= 0 && queueIndex + 1 < queueSize) moveAudio(1)
            else exo.pause()
        }
    }

    private fun LanFailure.unauthorized() = denied || status == 401 || status == 403

    private fun failed(error: Exception) = when (error) {
        is MediaVersionMismatchException -> changed()
        is HostKeyChangedException -> finish(PlaybackCloseReason.HOST_KEY_CHANGED)
        is LanFailure -> finish(if (error.unauthorized()) PlaybackCloseReason.ACCESS_DENIED else PlaybackCloseReason.UNAVAILABLE)
        else -> finish(PlaybackCloseReason.CONNECTION_LOST)
    }

    private fun changed() = finish(PlaybackCloseReason.MEDIA_INVALIDATED)

    fun finish(
        reason: PlaybackCloseReason = PlaybackCloseReason.VOLUNTARY_CLOSE,
        save: Boolean = reason == PlaybackCloseReason.VOLUNTARY_CLOSE ||
            reason == PlaybackCloseReason.CONNECTION_LOST || reason == PlaybackCloseReason.UNAVAILABLE
    ) {
        val request = current ?: return
        if (save) checkpoint()
        current = null
        setTimer(SleepTimer.OFF)
        externalTracks = null
        clearSubtitles()
        restoreOriginal = false
        selectedAudioTrackId = "default"
        retire(player.clock?.sessionId)
        exo.pause()
        exo.stop()
        exo.clearMediaItems()
        player.clock = null
        request.finished(reason)
    }

    fun release() {
        finish()
        main.cancel()
        work.complete()
        exo.removeListener(this)
        player.release()
    }
}
