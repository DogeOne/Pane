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

/** One biometric grant, one session. All state and callbacks are confined to the main dispatcher.
 * Child failures cancel the other calls, including a stream blocked in an HTTP/2 read. */
internal class RemoteController(private val client: PaneLanApi) {
    private val input = RemoteInputBatcher()
    private lateinit var scope: CoroutineScope
    private lateinit var session: RemoteControlSession
    private var video: Job? = null
    private var clipboard: Job? = null

    suspend fun run(
        monitor: Int, quality: RemoteQuality, gate: AuthGate, token: OperationAuthToken,
        ready: (RemoteControlSession) -> Unit, failed: suspend (Exception) -> Unit
    ) {
        var created: RemoteControlSession? = null
        try {
            coroutineScope {
                scope = this
                session = withCall { call ->
                    // Keep the ID even when cancellation wins the dispatch back to Main.
                    client.startRemoteControl(monitor, quality, gate, token, call).also { created = it }
                }
                ready(session)
                if (!session.allowInput) awaitCancellation()
                input.sendBatches { events -> withCall { client.remoteInput(session.sessionId, events, it) } }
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
        video?.cancel()
        val job = scope.launch {
            withCall { call ->
                factory().use { sink -> client.streamRemote(session.sessionId, call, sink::submit) }
            }
            throw EOFException("Remote stream ended")
        }
        video = job
        return Closeable { job.cancel() }
    }

    fun offer(event: RemoteInput): Boolean = !session.allowInput || input.offer(event)

    fun clipboard(push: String?, complete: (String?) -> Unit) {
        if (!session.allowClipboard || clipboard?.isActive == true) return
        clipboard = scope.launch {
            val text = try {
                withCall { call ->
                    if (push == null) client.pullRemoteClipboard(session.sessionId, call)
                    else {
                        client.pushRemoteClipboard(session.sessionId, push, call)
                        push
                    }
                }
            } catch (e: Exception) {
                if (e is CancellationException || e is HostKeyChangedException ||
                    e is LanFailure && e.status in setOf(401, 403, 409)) throw e
                null
            }
            complete(text)
        }
    }
}
