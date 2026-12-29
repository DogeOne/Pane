package dev.pane.app.player

import dev.pane.app.api.*
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.PlaybackProgressEntity
import dev.pane.app.protocol.FileVersion
import dev.pane.app.transport.MediaCall
import java.io.IOException
import java.time.Instant

data class Movie(val host: String, val share: String, val path: String, val version: FileVersion, val duration: Long,
                 val tracks: List<Track> = emptyList(), val audioOnly: Boolean = false) {
    val audioTracks = tracks.filter { it.type == "audio" }
    val subtitleTracks = tracks.filter { it.type == "subtitle" && (it.subtitleKind == "text" || it.subtitleKind == "bitmap") }
}

/** A stale PC record is a reset, not a reason to resurrect an old local position. */
internal class ResumeProgress(
    private val movie: Movie,
    private val readRemote: (MediaCall) -> SavedProgress?,
    private val readLocal: () -> PlaybackProgressEntity?,
    private val writeLocal: (PlaybackProgressEntity) -> Unit,
    private val writeRemote: (Long, MediaCall) -> Unit
) {
    constructor(movie: Movie, repository: PaneRepository, api: PaneLanApi) : this(
        movie, { api.getPlaybackProgress(movie.share, movie.path, it) },
        { repository.progress(movie.host, movie.share, movie.path) }, repository::save,
        { at, call -> api.savePlaybackProgress(movie.share, movie.path, movie.version, at, movie.duration, call) }
    )

    fun load(call: MediaCall = MediaCall()): Long {
        val remote = try {
            readRemote(call)
        } catch (_: MediaVersionMismatchException) {
            return 0
        } catch (e: LanFailure) {
            if (e.status == 403 || e.status == 401) throw e
            null
        } catch (_: IOException) { null }
        val position = if (remote != null) {
            if (remote.version != movie.version) return 0
            remote.positionMs
        } else {
            val local = readLocal() ?: return 0
            if (local.fileVersionJson != movie.version.canonical) return 0
            local.positionMs
        }
        return position.takeIf { it in 0 until movie.duration } ?: 0
    }

    fun save(position: Long, call: MediaCall = MediaCall()) {
        val at = position.coerceIn(0, movie.duration)
        val record = PlaybackProgressEntity(movie.host, movie.share, movie.path, movie.version.canonical,
            at, movie.duration, Instant.now().epochSecond)
        writeLocal(record)
        writeRemote(at, call)
    }
}
