@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.player

import android.content.Context
import androidx.media3.common.AudioAttributes
import androidx.media3.common.C
import androidx.media3.common.PlaybackException
import androidx.media3.common.Player
import androidx.media3.exoplayer.DefaultLoadControl
import androidx.media3.exoplayer.ExoPlayer
import dev.pane.app.api.*
import dev.pane.app.transport.HostKeyChangedException
import dev.pane.app.transport.MediaCall
import kotlinx.coroutines.*
import kotlinx.coroutines.channels.Channel
import java.time.Instant
import java.util.concurrent.atomic.AtomicBoolean

internal data class PlaybackRequest(
    val movie: Movie, val resume: Long, val progress: ResumeProgress,
    val connect: ((Long) -> Unit) -> PaneLanApi,
    val finished: (String?) -> Unit
)

/** Service-owned. Only the loader, grant acquisition and persistence use worker threads. */
internal class PlaybackController(context: Context) : Player.Listener {
    private val main = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private val work = SupervisorJob()
    private val io = CoroutineScope(work + Dispatchers.IO)
    private val saves = Channel<Pair<PlaybackRequest, Long>>(Channel.UNLIMITED)
    private val exo = ExoPlayer.Builder(context)
        .setAudioAttributes(AudioAttributes.DEFAULT, true)
        .setHandleAudioBecomingNoisy(true)
        .setWakeMode(C.WAKE_MODE_NETWORK)
        .setLoadControl(DefaultLoadControl.Builder().setBufferDurationsMs(5_000, 15_000, 750, 1_500)
            .setBackBuffer(10_000, true).build())
        .build()
    val player = UnifiedTimelinePlayer(exo, ::seek) { finish() }
    private var current: PlaybackRequest? = null
    private var opening: Job? = null
    private var starting: Pair<PaneLanApi, MediaCall>? = null
    private var loads: MediaLoads? = null
    private var expiresAt = Instant.MAX
    private var cleanup: Job? = null

    init {
        exo.addListener(this)
        io.launch {
            for ((request, at) in saves) {
                try { request.progress.save(at) }
                catch (_: MediaVersionMismatchException) {
                    main.launch { if (request === current) changed() }
                } catch (_: Exception) { /* Room is written first. Retry the PC at the next checkpoint. */ }
            }
        }
        main.launch {
            while (isActive) {
                delay(5_000)
                checkpoint()
                val time = player.clock ?: continue
                val media = loads ?: continue
                if (Instant.now().plusSeconds(15) >= expiresAt) {
                    // A new connection releases the previous pin, so its expiry cannot taint the new epoch.
                    start(time.restart(player.currentPosition, time.quality, time.mode == Mode.TRANSCODE_HLS))
                    continue
                }
                val session = time.sessionId
                val playhead = player.currentPosition
                val report = time.window.copy(position = playhead)
                try {
                    withContext(Dispatchers.IO) {
                        media.api.diagnostics()
                        if (session != null && playhead in report.start until report.end)
                            media.api.reportPosition(session, report)
                    }
                } catch (e: Exception) {
                    if (loads === media && isActive) failed(e)
                }
            }
        }
    }

    fun play(request: PlaybackRequest) {
        finish()
        current = request
        val time = PlaybackTimelineCoordinator(request.movie.duration)
        player.clock = time
        exo.playWhenReady = true
        start(time.restart(request.resume, Quality.ORIGINAL))
    }

    fun checkpoint() {
        val request = current ?: return
        saves.trySend(request to player.currentPosition)
    }

    fun quality(quality: Quality) {
        val time = player.clock ?: return
        if (time.quality != quality) start(time.restart(player.currentPosition, quality))
    }

    private fun seek(target: Long) {
        val time = player.clock ?: return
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
                if (session != null) runCatching { it.stopPlayback(session) }
            }
        }
    }

    private fun start(plan: PlaybackTimelineCoordinator.Start) {
        val request = current ?: return
        val time = player.clock ?: return
        retire(plan.previousSession)
        exo.stop()
        exo.clearMediaItems()
        player.refresh()
        opening = main.launch {
            delay(100) // Coalesce scrubbing and headset repeats, including while a previous start is pending.
            cleanup?.join()
            val seen = AtomicBoolean()
            var api: PaneLanApi? = null
            var delivery: Delivery? = null
            var installed = false
            try {
                val client = withContext(Dispatchers.IO) {
                    request.connect {
                        if (seen.getAndSet(true)) main.launch {
                            if (current === request && (loads?.api === api || starting?.first === api)) changed()
                        }
                    }.also { api = it }
                }
                val call = MediaCall()
                starting = client to call
                val movie = request.movie
                val entry = withContext(Dispatchers.IO) {
                    val entry = client.stat(movie.share, movie.path)
                    if (entry.directory || entry.version != movie.version) throw MediaVersionMismatchException()
                    if (plan.quality != Quality.ORIGINAL) {
                        // The daemon accepts a start strictly before EOF.
                        val at = minOf(plan.target, movie.duration - 1)
                        delivery = client.startPlayback(StartRequest(entry.fileId, entry.version, at, plan.quality, plan.hls), call)
                    }
                    entry
                }
                if (current !== request || !time.install(plan, delivery)) return@launch
                starting = null
                val media = MediaLoads(client) {
                    main.launch { if (loads?.api === client) changed() }
                }
                loads = media
                installed = true
                expiresAt = entry.expiresAt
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
                    null -> media.original(entry)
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
                else failed(e)
            } finally {
                val opened = api
                if (opened != null && !installed) {
                    withContext(NonCancellable + Dispatchers.IO) {
                        opened.use {
                            it.flushCancellation()
                            delivery?.let { d -> runCatching { it.stopPlayback(d.sessionId) } }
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
        if (causes.any { it is MediaVersionMismatchException }) return changed()
        if (causes.any { it is LanFailure && it.denied || it is HostKeyChangedException })
            return finish("Playback authorization lost. Reconnect to the computer.", save = false)
        val position = player.currentPosition
        when {
            time.mode == Mode.ORIGINAL && error.errorCode in 3000..4999 ->
                start(time.restart(position, Quality.HD))
            time.mode == Mode.TRANSCODE_FMP4 -> start(time.restart(position, time.quality, hls = true))
            else -> finish("Playback interrupted. Check the LAN connection or file format.")
        }
    }

    override fun onPlayWhenReadyChanged(playWhenReady: Boolean, reason: Int) {
        if (!playWhenReady) checkpoint()
    }

    override fun onPlaybackStateChanged(playbackState: Int) {
        if (playbackState == Player.STATE_ENDED) checkpoint()
    }

    private fun failed(error: Exception) = when (error) {
        is MediaVersionMismatchException -> changed()
        is HostKeyChangedException -> finish("Host key changed. Pair again.", save = false)
        is LanFailure -> finish(if (error.denied) "Playback permission denied." else "Playback unavailable on this computer.")
        else -> finish("Connection interrupted. Check the LAN and reconnect.")
    }

    private fun changed() = finish("Source changed. Refresh the folder and reopen the file.", save = false)

    fun finish(message: String? = null, save: Boolean = true) {
        val request = current ?: return
        if (save) checkpoint()
        current = null
        retire(player.clock?.sessionId)
        exo.pause()
        exo.stop()
        exo.clearMediaItems()
        player.clock = null
        request.finished(message)
    }

    fun release() {
        finish()
        main.cancel()
        saves.close()
        work.complete()
        exo.removeListener(this)
        player.release()
    }
}
