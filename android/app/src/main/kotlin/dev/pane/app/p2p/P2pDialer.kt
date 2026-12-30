package dev.pane.app.p2p

import com.google.gson.JsonObject
import dev.pane.app.data.PaneRepository
import dev.pane.app.protocol.*
import dev.pane.app.transport.*
import kotlinx.coroutines.*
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

    private suspend fun negotiate(
        lease: PaneRepository.SignalLease, client: SignalMailboxClient, session: P2pSession,
        peer: P2pPeerConnection, transcript: SignedSignal
    ) = coroutineScope {
        val epoch = now().epochSecond
        val channel = lease.withKey {
            Channels.window(it, lease.hostId, lease.phone.id, epoch, RENDEZVOUS_EPOCH_SECONDS)
                .single { c -> c.bucket == epoch / RENDEZVOUS_EPOCH_SECONDS }.channelId
        } ?: throw IOException("Pairing retired")
        val cursor = cursors.origin(client.baseUrl)
        fun begin() = cursor.begin(channel, clockMs()) ?: throw IOException("Mailbox throttled")

        suspend fun post(message: JsonObject) {
            val poll = begin()
            val envelope = lease.withKey { SignalBox.seal(it, channel, Wire.canonical(message)) }
                ?: throw IOException("Pairing retired")
            val receipt = withCall { client.postBox(channel, envelope, it) }
            cursor.posted(channel, poll, receipt)
        }

        post(transcript.offer(peer.createOffer()))
        val answered = CompletableDeferred<Unit>()
        // Polling and trickling must make progress independently. Closing the channel or
        // cancelling this scope also cancels the underlying OkHttp calls via withCall.
        val reader = launch {
            while (isActive) {
                val poll = begin()
                val batch = withCall { client.pollBoxes(channel, poll.after, 2, it, poll.boot) }
                if (!cursor.received(channel, poll, batch)) continue
                val messages = lease.withKey { key ->
                    batch.envelopes.mapNotNull { runCatching { SignalBox.open(key, channel, it) }.getOrNull() }
                } ?: throw IOException("Pairing retired")
                // A channel also contains our own messages, rendezvous and old sessions.
                for (wire in messages) {
                    ensureActive()
                    if (!answered.isCompleted) {
                        val sdp = lease.commitIfAlive { runCatching { transcript.verifyAnswer(wire) }.getOrNull() }
                            ?: continue
                        peer.setRemoteAnswer(sdp)
                        answered.complete(Unit)
                    } else {
                        val ice = lease.commitIfAlive { runCatching { transcript.verifyCandidate(wire) }.getOrNull() }
                            ?: continue
                        peer.addRemoteCandidate(ice)
                    }
                }
                if (messages.isEmpty()) delay(50)
            }
        }
        val writer = launch {
            answered.await()
            for (ice in session.candidates) {
                val signed = runCatching { transcript.candidate(ice) }.getOrNull() ?: continue
                post(signed)
            }
        }
        try {
            answered.await()
            session.opened.await()
        } finally {
            reader.cancel()
            writer.cancel()
        }
    }
}
