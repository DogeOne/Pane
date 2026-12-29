package dev.pane.app.remote

import dev.pane.app.api.LanFailure
import dev.pane.app.api.PaneLanApi
import dev.pane.app.api.RemoteControlSession
import dev.pane.app.api.RemoteQuality
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationAuthToken
import dev.pane.app.transport.HostKeyChangedException
import dev.pane.app.transport.withCall
import kotlinx.coroutines.*
import java.io.Closeable
import java.io.EOFException

/** Serialize construction and release, including destruction while the IO task is still starting.
 * Never hold this monitor for network reads or submit, which can overlap a synchronous close. */
private class RemoteDisplay : Closeable {
    private var closed = false
    private var decoder: RemoteFrameSink? = null

    @Synchronized fun open(factory: () -> RemoteFrameSink): RemoteFrameSink? {
        if (closed) return null
        return factory().also { decoder = it }
    }

    @Synchronized override fun close() {
        if (closed) return
        closed = true
        decoder?.close()
        decoder = null
    }
}

/** One biometric grant, one session. All state and callbacks are confined to the main dispatcher.
 * Child failures cancel the other calls, including a stream blocked in an HTTP/2 read. */
internal class RemoteController(private val client: PaneLanApi) {
    private var input: RemoteInputBatcher? = null
    private lateinit var scope: CoroutineScope
    private lateinit var session: RemoteControlSession
    private var video: Closeable? = null
    private var clipboard: Job? = null

    suspend fun run(
        monitor: Int, quality: RemoteQuality, gate: AuthGate, token: OperationAuthToken,
        onSession: (RemoteControlSession) -> Unit, failed: suspend (Exception) -> Unit
    ) {
        var created: RemoteControlSession? = null
        try {
            coroutineScope {
                scope = this
                session = withCall { call ->
                    // Keep the ID even when cancellation wins the dispatch back to Main.
                    client.startRemoteControl(monitor, quality, gate, token, call).also { created = it }
                }
                if (session.allowInput) input = RemoteInputBatcher()
                onSession(session)
                try {
                    input?.sendBatches { events -> withCall { client.remoteInput(session.sessionId, events, it) } }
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
            created?.let { active ->
                withContext(NonCancellable) {
                    runCatching {
                        withTimeout(1500L) { withCall { client.stopRemoteControl(active.sessionId, it) } }
                    }
                }
            }
        }
    }

    fun display(factory: () -> RemoteFrameSink): Closeable {
        video?.close()
        val display = RemoteDisplay()
        val sessionId = session.sessionId
        val job = scope.launch {
            withCall { call ->
                display.use {
                    val sink = it.open(factory) ?: return@withCall
                    client.streamRemote(sessionId, call, sink::submit)
                }
            }
            throw EOFException("Remote stream ended")
        }
        return Closeable {
            // withCall cancels the HTTP/2 MediaCall immediately. Do not join the main-dispatched job.
            job.cancel()
            display.close()
        }.also { video = it }
    }

    fun offer(event: RemoteInput): Boolean = input?.offer(event) ?: true

    fun clipboard(push: String?, complete: (String?) -> Unit) {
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
                if (e is LanFailure && e.status in setOf(401, 403, 409) &&
                    !(e.denied && e.code == "remote_clipboard_disabled")) throw e
                null
            }
            complete(text)
        }
    }
}
