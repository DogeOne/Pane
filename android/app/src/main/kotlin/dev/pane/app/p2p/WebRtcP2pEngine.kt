package dev.pane.app.p2p

import android.content.Context
import dev.pane.app.protocol.SignalCandidate
import dev.pane.app.protocol.directCandidateTypes
import dev.pane.app.protocol.normalizeFingerprint
import kotlinx.coroutines.CompletableDeferred
import org.webrtc.*
import org.webrtc.PeerConnection.*
import java.io.IOException
import java.nio.ByteBuffer
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.math.roundToLong

internal class WebRtcP2pEngine(context: Context) : P2pEngine {
    private val app = context.applicationContext

    private companion object {
        private var instance: PeerConnectionFactory? = null
        @Synchronized fun factory(app: Context): PeerConnectionFactory {
            instance?.let { return it }
            PeerConnectionFactory.initialize(
                PeerConnectionFactory.InitializationOptions.builder(app).createInitializationOptions()
            )
            val options = PeerConnectionFactory.Options().apply {
                networkIgnoreMask = PeerConnectionFactory.Options.ADAPTER_TYPE_VPN or
                    PeerConnectionFactory.Options.ADAPTER_TYPE_LOOPBACK
            }
            return PeerConnectionFactory.builder().setOptions(options).createPeerConnectionFactory()
                .also { instance = it }
        }
    }

    override fun create(stunUris: List<String>, events: P2pEvents): P2pPeerConnection {
        val servers = StunServerValidation.uris(stunUris).map { IceServer.builder(it).createIceServer() }
        val config = RTCConfiguration(servers).apply {
            sdpSemantics = SdpSemantics.UNIFIED_PLAN
            keyType = KeyType.ECDSA
            iceTransportsType = IceTransportsType.ALL
            continualGatheringPolicy = ContinualGatheringPolicy.GATHER_ONCE
            tcpCandidatePolicy = TcpCandidatePolicy.DISABLED
        }
        return NativePeer(factory(app), config, events)
    }
}

private class NativePeer(
    factory: PeerConnectionFactory, config: RTCConfiguration, private val events: P2pEvents
) : P2pPeerConnection, PeerConnection.Observer, DataChannel.Observer {
    private val closed = AtomicBoolean()
    private val opened = AtomicBoolean()
    private val pc = factory.createPeerConnection(config, this) ?: throw IOException("WebRTC setup failed")
    private val channel: DataChannel

    init {
        try {
            pc.setAudioPlayout(false)
            pc.setAudioRecording(false)
            channel = checkNotNull(pc.createDataChannel("pane-h2", DataChannel.Init().apply {
                ordered = true
                maxRetransmits = -1
                maxRetransmitTimeMs = -1
            }))
            channel.registerObserver(this)
        } catch (e: Exception) {
            pc.dispose()
            throw e
        }
    }

    // Serialize JNI entry with disposal. WebRTC callbacks must never wait for this lock or
    // synchronously dispose their own observer on the signaling thread.
    private inline fun <T> native(block: () -> T): T = synchronized(this) {
        if (closed.get()) throw IOException("WebRTC closed")
        block()
    }

    private class SdpResult : SdpObserver {
        val done = CompletableDeferred<SessionDescription?>()
        override fun onCreateSuccess(value: SessionDescription) { done.complete(value) }
        override fun onSetSuccess() { done.complete(null) }
        override fun onCreateFailure(error: String) { done.completeExceptionally(IOException("Offer failed")) }
        override fun onSetFailure(error: String) { done.completeExceptionally(IOException("SDP rejected")) }
    }

    override suspend fun createOffer(): String {
        val create = SdpResult()
        native { pc.createOffer(create, MediaConstraints()) }
        val offer = checkNotNull(create.done.await())
        val set = SdpResult()
        native { pc.setLocalDescription(set, offer) }
        set.done.await()
        return offer.description
    }

    override suspend fun setRemoteAnswer(sdp: String) {
        val set = SdpResult()
        native { pc.setRemoteDescription(set, SessionDescription(SessionDescription.Type.ANSWER, sdp)) }
        set.done.await()
    }

    override fun addRemoteCandidate(ice: SignalCandidate) = native {
        if (!ice.isDirect() || !pc.addIceCandidate(IceCandidate(ice.mid, ice.index, ice.candidate)))
            throw IOException("ICE candidate rejected")
    }

    override suspend fun inspectTransport(): P2pTransportVerification? {
        val result = CompletableDeferred<P2pTransportVerification?>()
        native { pc.getStats { report -> result.complete(readTransport(report.statsMap)) } }
        return result.await()
    }

    override fun bufferedAmount() = native { channel.bufferedAmount() }
    override fun send(bytes: ByteArray) = native {
        bytes.size in 1..MAX_CHUNK && channel.send(DataChannel.Buffer(ByteBuffer.wrap(bytes), true))
    }

    override fun onIceCandidate(candidate: IceCandidate) {
        val sdp = candidate.sdp
        if (sdp.any { it in "\r\n\u0000" }) return
        val ice = SignalCandidate(sdp.trim(), candidate.sdpMid ?: return, candidate.sdpMLineIndex)
        if (ice.isDirect()) events.onLocalCandidate(ice)
    }

    override fun onStateChange() {
        when (channel.state()) {
            DataChannel.State.OPEN -> if (opened.compareAndSet(false, true)) events.onOpen()
            DataChannel.State.CLOSING, DataChannel.State.CLOSED -> close()
            else -> Unit
        }
    }

    override fun onMessage(buffer: DataChannel.Buffer) {
        if (!buffer.binary || buffer.data.remaining() !in 1..MAX_CHUNK) return close()
        events.onMessage(ByteArray(buffer.data.remaining()).also { buffer.data.get(it) })
    }

    override fun onBufferedAmountChange(previousAmount: Long) = events.onBufferedAmountChange()
    override fun onSelectedCandidatePairChanged(event: CandidatePairChangeEvent) {
        if (opened.get()) close()
    }
    override fun onIceConnectionChange(state: IceConnectionState) {
        if (state == IceConnectionState.DISCONNECTED || state == IceConnectionState.FAILED ||
            state == IceConnectionState.CLOSED) close()
    }
    override fun onConnectionChange(state: PeerConnectionState) {
        if (state == PeerConnectionState.DISCONNECTED || state == PeerConnectionState.FAILED ||
            state == PeerConnectionState.CLOSED) close()
    }
    override fun onDataChannel(extra: DataChannel) {
        disposal.execute { extra.dispose() }
        close()
    }
    override fun onAddStream(stream: MediaStream) = close()
    override fun onRemoveStream(stream: MediaStream) = Unit
    override fun onSignalingChange(state: SignalingState) = Unit
    override fun onIceConnectionReceivingChange(receiving: Boolean) = Unit
    override fun onIceGatheringChange(state: IceGatheringState) = Unit
    override fun onIceCandidatesRemoved(candidates: Array<out IceCandidate>) = Unit
    override fun onRenegotiationNeeded() = Unit

    override fun close() {
        if (closed.compareAndSet(false, true)) {
            events.onClosed()
            disposal.execute {
                synchronized(this) {
                    channel.unregisterObserver()
                    channel.close()
                    channel.dispose()
                    pc.dispose()
                }
            }
        }
    }

    companion object {
        private val disposal = Executors.newSingleThreadExecutor()
    }
}

// Follow references from the active transport only. An unrelated certificate or pair
// elsewhere in the report is never evidence for this channel.
internal fun readTransport(stats: Map<String, RTCStats>): P2pTransportVerification? {
    val transport = stats.values.singleOrNull { it.type == "transport" &&
        (it.members["dtlsState"] == null || it.members["dtlsState"] == "connected") }?.members ?: return null
    fun stat(id: Any?, type: String) = stats[id as? String]?.takeIf { it.type == type }?.members
    val cert = stat(transport["remoteCertificateId"], "certificate") ?: return null
    if (!(cert["fingerprintAlgorithm"] as? String).equals("sha-256", true)) return null
    val fingerprint = cert["fingerprint"] as? String ?: return null
    val pin = runCatching { normalizeFingerprint(fingerprint) }.getOrNull() ?: return null
    val selected = transport["selectedCandidatePairId"]
    val pair = if (selected != null) stat(selected, "candidate-pair")
        else stats.values.singleOrNull { it.type == "candidate-pair" &&
            it.members["nominated"] == true && it.members["state"] == "succeeded" }?.members
    if (pair == null || pair["state"] != "succeeded") return null
    val local = stat(pair["localCandidateId"], "local-candidate") ?: return null
    val remote = stat(pair["remoteCandidateId"], "remote-candidate") ?: return null
    fun Map<String, Any>.address() = (get("address") ?: get("ip")) as? String
    fun Map<String, Any>.port() = (get("port") as? Number)?.toInt()?.takeIf { it in 1..65535 }
    fun Map<String, Any>.type() = (get("candidateType") as? String)?.takeIf { it in directCandidateTypes }
    val rtt = (pair["currentRoundTripTime"] as? Number)?.toDouble()?.takeIf { it.isFinite() && it >= 0 }
    return P2pTransportVerification(pin, local.type() ?: return null, remote.type() ?: return null,
        local.address(), remote.address(), local.port() ?: return null, remote.port() ?: return null,
        rtt?.let { (it * 1000).roundToLong() })
}
