package dev.pane.app.p2p

import dev.pane.app.protocol.SignalCandidate
import java.io.Closeable

internal const val MAX_CHUNK = 16_384

internal data class P2pTransportVerification(
    val remoteCertSha256: String,
    val localCandidateType: String,
    val remoteCandidateType: String,
    val localAddress: String?,
    val remoteAddress: String?,
    val localPort: Int,
    val remotePort: Int,
    val rttMs: Long? = null
)

internal fun interface P2pEngine {
    fun create(stunUris: List<String>, events: P2pEvents): P2pPeerConnection
}

internal interface P2pEvents {
    fun onLocalCandidate(ice: SignalCandidate)
    fun onOpen()
    fun onMessage(bytes: ByteArray)
    fun onBufferedAmountChange()
    fun onClosed()
}

internal interface P2pPeerConnection : Closeable {
    suspend fun createOffer(): String
    suspend fun setRemoteAnswer(sdp: String)
    fun addRemoteCandidate(ice: SignalCandidate)
    suspend fun inspectTransport(): P2pTransportVerification?
    fun send(bytes: ByteArray): Boolean
    fun bufferedAmount(): Long
}
