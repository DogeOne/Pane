package dev.pane.app.remote

import dev.pane.app.api.LanFailure
import dev.pane.app.api.PaneLanApi
import dev.pane.app.api.RemoteControlSession
import dev.pane.app.api.RemoteQuality
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationAuthToken
import dev.pane.app.transport.HostKeyChangedException
import dev.pane.app.transport.MediaCall
import dev.pane.app.transport.withCall
import kotlinx.coroutines.*
import java.io.Closeable
import java.io.EOFException
import java.util.concurrent.atomic.AtomicLong

/** Serialize construction and release, including destruction while the IO task is still starting.
 * Never hold this monitor for network reads or submit, which can overlap a synchronous close. */
private class RemoteDisplay(private val factory: () -> RemoteFrameSink) : Closeable {
    private var closed = false
    private var decoder: RemoteFrameSink? = null

    fun submit(frame: RemoteFrame, config: RemoteFrame?) {
        var sendConfig = false
        val sink = synchronized(this) {
            if (closed) return
            decoder ?: run {
                if (frame.flags and FLAG_KEYFRAME == 0 || frame.payload.isEmpty()) return
                factory().also {
                    decoder = it
                    sendConfig = frame.flags and FLAG_CONFIG == 0
                }
            }
        }
        if (sendConfig && config != null) sink.submit(config)
        sink.submit(frame)
    }

    @Synchronized override fun close() {
        if (closed) return
        closed = true
        decoder?.close()
        decoder = null
    }
}

/** One biometric grant, one session. All state and callbacks are confined to the main dispatcher.
 * Optional audio may end independently of the display and input streams. */
internal class RemoteController(
    private val client: PaneLanApi,
    private val audioFactory: (() -> Unit) -> RemoteAudioSink
) {
    private var audio: RemoteAudioSink? = null
    private var muted = false
    @Volatile private var audioCall: MediaCall? = null
    private var input: RemoteInputBatcher? = null
    private lateinit var scope: CoroutineScope
    private lateinit var session: RemoteControlSession
    @Volatile private var display: RemoteDisplay? = null
    private var streaming = false
    private var expiry: Job? = null
    val bytes = AtomicLong()
    val decoded = AtomicLong()
    private var clipboard: Job? = null

    suspend fun run(
        monitor: Int, quality: RemoteQuality, gate: AuthGate, token: OperationAuthToken,
        displayId: String?, holdLeaseSupported: Boolean, enableAudio: Boolean,
        onSession: (RemoteControlSession) -> Unit, failed: suspend (Exception) -> Unit
    ) {
        var created: RemoteControlSession? = null
        try {
            coroutineScope {
                scope = this
                session = withCall { call ->
                    // Keep the ID even when cancellation wins the dispatch back to Main.
                    client.startRemoteControl(monitor, quality, gate, token, call, displayId, holdLeaseSupported, enableAudio)
                        .also { created = it }
                }
                if (session.allowInput) input = RemoteInputBatcher()
                onSession(session)
                if (session.allowAudio) launch { receiveAudio(onSession) }
                try {
                    input?.sendBatches(session.holdLeaseMs) { events ->
                        withCall { call ->
                            if (events.isEmpty()) client.keepRemoteInput(session, call)
                            else client.remoteInput(session.sessionId, events, call)
                        }
                    }
                } catch (e: LanFailure) {
                    if (!e.denied || e.code != "remote_input_disabled") throw e
                    // Discard queued gestures and publish the downgrade without cancelling video or clipboard.
                    input = null
                    session = session.copy(allowInput = false)
                    onSession(session)
                }
                awaitCancellation()
            }
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            failed(e)
        } finally {
            input = null
            display?.close()
            display = null
            created?.let { active ->
                withContext(NonCancellable) {
                    runCatching {
                        withTimeout(1500L) { withCall { client.stopRemoteControl(active.sessionId, it) } }
                    }
                }
            }
        }
    }

    private suspend fun receiveAudio(onSession: (RemoteControlSession) -> Unit) {
        val id = session.sessionId
        try {
            val sink = audioFactory { audioCall?.cancel() }
            audio = sink
            if (muted) sink.setMuted(true)
            withCall { call ->
                audioCall = call
                client.streamRemoteAudio(id, call) { frame ->
                    if (frame.flags != FLAG_AUDIO_HEARTBEAT) sink.submit(frame)
                }
            }
        } catch (e: Exception) {
            if (e is CancellationException || e is HostKeyChangedException ||
                e is LanFailure && (e.status == 401 || e.status == 403 && !e.denied)) throw e
            // Structured audio denials, unsupported hosts, corrupt streams and codec errors are local to audio.
        } finally {
            audioCall = null
            closeAudio()
        }
        currentCoroutineContext().ensureActive()
        session = session.copy(allowAudio = false)
        onSession(session)
    }

    fun setMuted(muted: Boolean) {
        this.muted = muted
        try { audio?.setMuted(muted) } catch (_: Exception) { audioCall?.cancel() }
    }

    fun closeAudio() {
        audioCall?.cancel()
        val sink = audio ?: return
        audio = null
        runCatching { sink.close() }
    }

    fun display(factory: () -> RemoteFrameSink): Closeable {
        expiry?.cancel()
        display?.close()
        val next = RemoteDisplay(factory)
        display = next
        if (!streaming) {
            streaming = true
            val id = session.sessionId
            scope.launch {
                withCall { call ->
                    var config: RemoteFrame? = null
                    client.streamRemote(id, call) { frame ->
                        bytes.addAndGet(13L + frame.payload.size)
                        if (frame.flags and (FLAG_CONFIG or FLAG_KEYFRAME) == FLAG_CONFIG) config = frame
                        display?.submit(frame, config)
                    }
                }
                throw EOFException("Remote stream ended")
            }
        }
        return Closeable {
            // Surface callbacks run on Main. An obsolete handle must never detach its replacement.
            if (display === next) {
                display = null
                next.close()
                expiry = scope.launch {
                    delay(3_000)
                    throw EOFException("Remote surface lost")
                }
            }
        }
    }

    fun offer(event: RemoteInput): Boolean = input?.offer(event) ?: true

    fun clipboard(push: String?, noText: () -> Unit, complete: (String?) -> Unit) {
        if (!session.allowClipboard || clipboard?.isActive == true) return
        val sessionId = session.sessionId
        clipboard = scope.launch {
            val text = try {
                withCall { call ->
                    if (push == null) client.pullRemoteClipboard(sessionId, call)
                    else {
                        client.pushRemoteClipboard(sessionId, push, call)
                        push
                    }
                }
            } catch (e: Exception) {
                if (e is CancellationException || e is HostKeyChangedException) throw e
                if (e is LanFailure && e.code == "clipboard_no_text" && push == null) {
                    noText()
                    return@launch
                }
                if (e is LanFailure && e.status in setOf(401, 403, 409) &&
                    !(e.denied && e.code == "remote_clipboard_disabled")) throw e
                null
            }
            complete(text)
        }
    }
}
