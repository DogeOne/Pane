package dev.pane.app.player

import android.content.SharedPreferences
import androidx.core.content.edit
import dev.pane.app.api.*
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.transport.withCall
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.PlaybackProgressEntity
import dev.pane.app.protocol.FileVersion
import dev.pane.app.transport.MediaCall
import kotlinx.coroutines.*
import java.io.IOException
import java.time.Instant

data class Movie(val host: String, val share: String, val path: String, val version: FileVersion, val duration: Long,
                 val tracks: List<Track> = emptyList(), val audioOnly: Boolean = false) {
    val audioTracks = tracks.filter { it.type == "audio" }
    val subtitleTracks = tracks.filter { it.type == "subtitle" && (it.subtitleKind == "text" || it.subtitleKind == "bitmap") }
}

/** The PC timestamps GET records but acknowledges PUT with an empty 204. Keep the
 * last observed baseline separate from the latest durable Room checkpoint. */
internal class ResumeProgress(
    private val movie: Movie,
    private val readRemote: (MediaCall) -> SavedProgress?,
    private val readLocal: () -> PlaybackProgressEntity?,
    private val writeLocal: (PlaybackProgressEntity) -> Unit,
    private val writeRemote: (Long, MediaCall) -> Unit,
    private val prefs: SharedPreferences? = null
) {
    constructor(movie: Movie, repository: PaneRepository, api: PaneLanApi, prefs: SharedPreferences,
                generation: PaneRepository.PairingGeneration) : this(
        movie, { api.getPlaybackProgress(movie.share, movie.path, it) },
        { repository.progress(movie.host, movie.share, movie.path) }, { record ->
            synchronized(repository) {
                check(repository.isGenerationLive(movie.host, generation))
                repository.save(record)
            }
        },
        { at, call -> api.savePlaybackProgress(movie.share, movie.path, movie.version, at, movie.duration, call) },
        prefs
    )

    val key = Triple(movie.host, movie.share, movie.path)
    private val id by lazy {
        listOf(movie.host, movie.share, movie.path, movie.version.canonical)
            .joinToString("\u0000").encodeToByteArray().sha256().hex()
    }
    private val lock get() = prefs ?: this
    private var baseline: String? = null
    private var pending: Long? = null

    private fun baseline() = if (prefs == null) baseline else prefs.getString(id, null)
    private fun pending() = if (prefs == null) pending else prefs.getLong("$id.pending", -1).takeIf { it >= 0 }
    private val SavedProgress.stamp get() = "pc:$positionMs/$durationMs/$updatedAt"

    private fun remember(pc: String?, local: Long?) {
        baseline = pc
        pending = local
        prefs?.edit {
            putString(id, pc)
            putLong("$id.pending", local ?: -1)
        }
    }

    fun load(call: MediaCall = MediaCall()): Long {
        var offline = false
        val remote = try {
            readRemote(call)
        } catch (_: MediaVersionMismatchException) {
            return 0
        } catch (e: LanFailure) {
            if (e.status == 403 || e.status == 401) throw e
            offline = true
            null
        } catch (_: IOException) {
            offline = true
            null
        }
        return synchronized(lock) {
            val local = readLocal()?.takeIf { it.fileVersionJson == movie.version.canonical }
            if (offline) return@synchronized playable(local?.positionMs)
            if (remote != null && remote.version != movie.version) {
                remember("reset", null)
                return@synchronized 0L
            }
            val before = baseline()
            // A previously observed PC record disappearing is itself a reset. A PC
            // with no progress history still permits the existing offline fallback.
            val missing = if (before == "reset" || before?.startsWith("pc:") == true) "reset" else null
            val stamp = remote?.stamp ?: missing
            val unchanged = stamp == before || (remote != null &&
                before?.removePrefix("pc:") == "put:${remote.positionMs}/${remote.durationMs}")
            val recover = local != null && pending() == local.positionMs && unchanged
            val at = if (recover || stamp == null) local?.positionMs else remote?.positionMs
            if (!recover && stamp != null && local != null && local.positionMs != (at ?: 0L)) {
                // A confirmed PC change must also survive a subsequent offline reopen.
                writeLocal(local.copy(positionMs = (at ?: 0L).coerceIn(0, movie.duration),
                    durationMs = movie.duration, updatedAtUtc = Instant.now().epochSecond))
            }
            remember(stamp, if (recover) at else null)
            playable(at)
        }
    }

    private fun playable(at: Long?) = at?.takeIf { it in 0 until movie.duration } ?: 0L

    fun checkpoint(position: Long): Long = synchronized(lock) {
        val at = position.coerceIn(0, movie.duration)
        writeLocal(PlaybackProgressEntity(movie.host, movie.share, movie.path, movie.version.canonical,
            at, movie.duration, Instant.now().epochSecond))
        remember(baseline(), at)
        at
    }

    fun publish(at: Long, call: MediaCall) {
        writeRemote(at, call)
        synchronized(lock) {
            val prefix = if (baseline()?.startsWith("pc:") == true) "pc:" else ""
            remember("${prefix}put:$at/${movie.duration}", pending()?.takeUnless { it == at })
        }
    }

    // A 204 contains no server timestamp. Refine the acknowledged position when
    // possible, so even an explicit edit back to that same point can be recognized.
    fun confirm(at: Long, call: MediaCall) {
        val pc = readRemote(call) ?: return
        if (pc.version != movie.version || pc.positionMs != at || pc.durationMs != movie.duration) return
        synchronized(lock) {
            if (baseline()?.removePrefix("pc:") == "put:$at/${movie.duration}") remember(pc.stamp, pending())
        }
    }

    fun save(position: Long, call: MediaCall = MediaCall()) = publish(checkpoint(position), call)
}

/** Only the most recent waiting sample matters on either side of the Room write.
 * Network I/O never holds the queue lock or blocks the local writer. */
internal class ProgressWriter(private val scope: CoroutineScope) {
    private class Save(val store: ResumeProgress, val at: Long, val failed: (Exception) -> Unit)
    private val local = mutableMapOf<Triple<String, String, String>, Save>()
    private val remote = mutableMapOf<Triple<String, String, String>, Save>()

    fun submit(store: ResumeProgress, at: Long, failed: (Exception) -> Unit) {
        scope.enqueue(local, Save(store, at, failed)) { save ->
            val position = save.store.checkpoint(save.at)
            enqueue(remote, Save(save.store, position, save.failed)) { next ->
                withCall { next.store.publish(next.at, it) }
                withCall { next.store.confirm(next.at, it) }
            }
        }
    }

    private fun CoroutineScope.enqueue(queue: MutableMap<Triple<String, String, String>, Save>, save: Save,
                                       process: suspend CoroutineScope.(Save) -> Unit) {
        val key = save.store.key
        if (synchronized(queue) { queue.put(key, save) } != null) return
        launch {
            var next = save
            while (true) {
                try {
                    process(next)
                } catch (e: Exception) {
                    next.failed(e)
                }
                next = synchronized(queue) {
                    if (queue[key] === next) {
                        queue.remove(key)
                        return@launch
                    }
                    checkNotNull(queue[key])
                }
            }
        }
    }
}
