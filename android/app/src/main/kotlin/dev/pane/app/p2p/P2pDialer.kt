package dev.pane.app.p2p

import com.google.gson.JsonObject
import dev.pane.app.data.PaneRepository
import dev.pane.app.protocol.*
import dev.pane.app.transport.*
import kotlinx.coroutines.*
import kotlinx.coroutines.selects.onTimeout
import kotlinx.coroutines.selects.select
import java.io.Closeable
import java.io.IOException
import java.net.SocketTimeoutException
import java.time.Instant

internal class P2pDialer(
    private val engine: P2pEngine,
    private val replay: PrefsSignalReplayCache,
    private val mailbox: (String) -> SignalMailboxClient = { SignalMailboxClient(it) },
    private val cursors: RelayCursors = RelayCursors(),
    private val now: () -> Instant = Instant::now,
    private val clockMs: () -> Long = { System.nanoTime() / 1_000_000 },
    private val timeoutMs: Long = 10_000
) {
    /** Takes ownership of the lease, including cancellation during the dispatcher hand-off. */
    suspend fun dial(
        lease: PaneRepository.SignalLease, hostSpki: ByteArray, origin: String, servers: List<String>
    ): P2pSession {
        val session = P2pSession(lease)
        try {
            withTimeoutOrNull(timeoutMs) {
                withContext(Dispatchers.IO) {
                    val job = currentCoroutineContext().job
                    val registration = lease.attach(Closeable { job.cancel() })
                    try {
                        val transcript = SignedSignal(lease.phone, lease.hostId, lease.hostPin, hostSpki, replay, now)
                        val peer = engine.create(StunServerValidation.uris(servers), session)
                        session.attach(peer)
                        mailbox(origin).use { client ->
                            lease.attach(client).use {
                                negotiate(lease, client, session, peer, transcript)
                            }
                        }
                        session.verify(peer.inspectTransport(), transcript.remoteFingerprints)
                    } finally {
                        registration.close()
                    }
                }
            } ?: throw SocketTimeoutException("P2P negotiation timed out")
            if (!session.isAllowed()) throw IOException("P2P session retired")
            return session
        } catch (e: Throwable) {
            session.close()
            currentCoroutineContext().ensureActive()
            throw when (e) {
                is IOException -> e
                is Exception, is LinkageError -> IOException("P2P negotiation failed", e)
                else -> e
            }
        }
    }

    private data class Answer(val channel: String, val sdp: String, val remaining: List<ByteArray>)

    @OptIn(ExperimentalCoroutinesApi::class)
    private suspend fun awaitAnswer(
        lease: PaneRepository.SignalLease, transcript: SignedSignal,
        postOffer: suspend (String) -> Unit, poll: suspend (String) -> List<ByteArray>
    ): Answer = coroutineScope {
        // One outstanding poll per bucket. A slow or throttled neighbor must not block
        // the other channel, and only this coroutine may mutate the signed transcript.
        val pending = mutableMapOf<String, Deferred<Result<List<ByteArray>>>>()
        fun start(channel: String, offer: Boolean) {
            pending[channel] = async {
                try {
                    if (offer) postOffer(channel)
                    Result.success(poll(channel))
                } catch (e: IOException) {
                    Result.failure(e)
                }
            }
        }

        var bucket = -1L
        var answer: Answer? = null
        try {
            while (answer == null) {
                ensureActive()
                val epoch = now().epochSecond
                val current = epoch / RENDEZVOUS_EPOCH_SECONDS
                if (current != bucket) {
                    val channels = lease.withKey {
                        Channels.rendezvous(it, lease.hostId, lease.phone.id, epoch)
                    } ?: throw IOException("Pairing retired")
                    val entered = channels.first()
                    if (bucket >= 0 && current > bucket && entered in pending) {
                        // Refresh the same offer at rotation without dropping an in-flight
                        // answer to the earlier copy or disturbing its poll cursor.
                        launch {
                            try { postOffer(entered) } catch (_: IOException) {
                                // The preposted copy still has a live reader.
                            }
                        }
                    }
                    for (channel in channels) if (channel !in pending) start(channel, offer = true)
                    bucket = current
                }
                val (channel, result) = select<Pair<String, Result<List<ByteArray>>>?> {
                    pending.forEach { (id, request) -> request.onAwait { id to it } }
                    // Check for rollover even if every long poll is still blocked.
                    onTimeout(250) { null }
                } ?: continue
                pending.remove(channel)
                if (result.isFailure && pending.isNotEmpty()) continue
                val messages = result.getOrThrow()
                for ((index, wire) in messages.withIndex()) {
                    ensureActive()
                    val sdp = lease.commitIfAlive { runCatching { transcript.verifyAnswer(wire) }.getOrNull() }
                        ?: continue
                    // The cursor already covers the whole batch, including any trickled ICE.
                    answer = Answer(channel, sdp, messages.drop(index + 1))
                    break
                }
                if (answer == null) start(channel, offer = false)
            }
            answer
        } finally {
            coroutineContext.cancelChildren()
        }
    }

    private suspend fun negotiate(
        lease: PaneRepository.SignalLease, client: SignalMailboxClient, session: P2pSession,
        peer: P2pPeerConnection, transcript: SignedSignal
    ) = coroutineScope {
        val cursor = cursors.origin(client.baseUrl)
        fun begin(channel: String) = cursor.begin(channel, clockMs()) ?: throw IOException("Mailbox throttled")

        suspend fun post(channel: String, message: JsonObject) {
            val poll = begin(channel)
            val envelope = lease.withKey { SignalBox.seal(it, channel, Wire.canonical(message)) }
                ?: throw IOException("Pairing retired")
            val receipt = withCall { client.postBox(channel, envelope, it) }
            cursor.posted(channel, poll, receipt)
        }

        suspend fun poll(channel: String): List<ByteArray> {
            val poll = begin(channel)
            val batch = withCall { client.pollBoxes(channel, poll.after, 2, it, poll.boot) }
            if (!cursor.received(channel, poll, batch)) return emptyList()
            val messages = lease.withKey { key ->
                batch.envelopes.mapNotNull { runCatching { SignalBox.open(key, channel, it) }.getOrNull() }
            } ?: throw IOException("Pairing retired")
            if (messages.isEmpty()) delay(50)
            return messages
        }

        // Sign exactly once. Each copy is sealed for its own channel by post().
        val offer = transcript.offer(peer.createOffer())
        val answer = awaitAnswer(lease, transcript, { post(it, offer) }, ::poll)
        peer.setRemoteAnswer(answer.sdp)
        // All remaining ICE stays on the verified answer's channel, even across rotation.
        val reader = launch {
            var messages = answer.remaining
            while (isActive) {
                for (wire in messages) {
                    ensureActive()
                    val ice = lease.commitIfAlive { runCatching { transcript.verifyCandidate(wire) }.getOrNull() }
                        ?: continue
                    peer.addRemoteCandidate(ice)
                }
                messages = poll(answer.channel)
            }
        }
        val writer = launch {
            for (ice in session.candidates) {
                val signed = runCatching { transcript.candidate(ice) }.getOrNull() ?: continue
                post(answer.channel, signed)
            }
        }
        try {
            session.opened.await()
        } finally {
            reader.cancel()
            writer.cancel()
        }
    }
}
