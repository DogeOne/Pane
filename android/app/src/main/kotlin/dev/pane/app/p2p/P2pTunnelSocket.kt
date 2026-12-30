package dev.pane.app.p2p

import dev.pane.app.data.PaneRepository
import dev.pane.app.lan.Endpoint
import dev.pane.app.protocol.SignalCandidate
import dev.pane.app.protocol.directCandidateTypes
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.channels.Channel
import java.io.*
import java.net.*
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

/** Owns the callbacks from before SDP generation until the last HTTP/2 stream closes. */
internal class P2pSession(private val lease: PaneRepository.SignalLease) : P2pEvents, Closeable {
    private val closed = AtomicBoolean()
    private val taken = AtomicBoolean()
    private val lock = Object()
    private val incoming = ArrayDeque<ByteArray>()
    private var offset = 0
    private var changes = 0L
    private var lost: (() -> Unit)? = null
    val opened = CompletableDeferred<Unit>()
    val candidates = Channel<SignalCandidate>(128)
    val generation get() = lease.generation
    val hostId get() = lease.hostId
    private lateinit var peer: P2pPeerConnection
    @Volatile private var verified: P2pTransportVerification? = null
    val pair get() = checkNotNull(verified)
    val local get() = endpoint(pair.localAddress, pair.localPort)
    val remote get() = endpoint(pair.remoteAddress, pair.remotePort)

    private fun endpoint(ip: String?, port: Int) = Endpoint(
        numericAddress(ip)?.takeUnless { it.isAnyLocalAddress || it.isMulticastAddress }
            ?: InetAddress.getLoopbackAddress(), port
    )

    fun attach(connection: P2pPeerConnection) {
        peer = connection
        if (closed.get()) {
            connection.close()
            throw IOException("WebRTC closed during setup")
        }
        lease.attach(this)
    }

    fun verify(report: P2pTransportVerification?, pins: Set<String>) {
        if (report == null || report.remoteCertSha256 !in pins ||
            report.localCandidateType !in directCandidateTypes || report.remoteCandidateType !in directCandidateTypes ||
            report.localPort !in 1..65535 || report.remotePort !in 1..65535 ||
            !lease.isAlive() || closed.get()) {
            close()
            throw IOException("Unverified WebRTC transport")
        }
        verified = report
    }

    fun isAllowed() = verified != null && lease.isAlive() && !closed.get()

    fun onLoss(action: () -> Unit) {
        synchronized(lock) {
            if (isAllowed()) {
                lost = action
                return
            }
        }
        action()
    }

    fun socket(): P2pTunnelSocket {
        if (!taken.compareAndSet(false, true) || !isAllowed()) {
            close()
            throw SocketException("Tunnel unavailable")
        }
        return P2pTunnelSocket(this)
    }

    override fun onOpen() { opened.complete(Unit) }
    override fun onLocalCandidate(ice: SignalCandidate) {
        if (verified == null && ice.isDirect()) candidates.trySend(ice)
    }

    override fun onMessage(bytes: ByteArray) {
        synchronized(lock) {
            if (isAllowed() && bytes.size in 1..MAX_CHUNK && incoming.size < 128) {
                incoming.addLast(bytes)
                lock.notifyAll()
                return
            }
        }
        close()
    }

    override fun onBufferedAmountChange() {
        synchronized(lock) {
            changes++
            lock.notifyAll()
        }
    }

    private fun await(nanos: Long = 0) {
        try {
            if (nanos == 0L) lock.wait() else TimeUnit.NANOSECONDS.timedWait(lock, nanos)
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
            throw InterruptedIOException()
        }
    }

    fun read(dst: ByteArray, start: Int, length: Int, timeout: Int): Int = synchronized(lock) {
        val deadline = System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(timeout.toLong())
        while (incoming.isEmpty() && isAllowed()) {
            val remaining = if (timeout == 0) 0 else deadline - System.nanoTime()
            if (timeout != 0 && remaining <= 0) throw SocketTimeoutException()
            await(remaining)
        }
        if (!isAllowed()) return -1
        val chunk = incoming.first()
        val n = minOf(length, chunk.size - offset)
        chunk.copyInto(dst, start, offset, offset + n)
        offset += n
        if (offset == chunk.size) {
            incoming.removeFirst()
            offset = 0
        }
        n
    }

    // Never hold the callback lock across JNI. A sequence number prevents a lost wakeup
    // when the native queue drains between bufferedAmount() and wait().
    fun write(chunk: ByteArray) {
        var draining = false
        while (isAllowed()) {
            val before = synchronized(lock) { changes }
            val amount = peer.bufferedAmount()
            if (if (draining) amount <= 64 * 1024 else amount + chunk.size <= 256 * 1024) {
                if (isAllowed() && peer.send(chunk)) return
                close()
                break
            }
            draining = true
            synchronized(lock) {
                if (changes == before && isAllowed()) await()
            }
        }
        throw SocketException("Tunnel closed")
    }

    override fun onClosed() = close()
    override fun close() {
        if (!closed.compareAndSet(false, true)) return
        val listener = synchronized(lock) {
            incoming.clear()
            lock.notifyAll()
            lost.also { lost = null }
        }
        opened.completeExceptionally(IOException("WebRTC closed"))
        candidates.close()
        if (::peer.isInitialized) peer.close()
        listener?.invoke()
        lease.close()
    }
}

/** OkHttp still calls connect() on the socket returned by SocketFactory. Only accept
 * the already authenticated ICE destination. There is no kernel TCP socket to reopen. */
internal class P2pTunnelSocket(private val session: P2pSession) : Socket() {
    private val local = session.local
    private val remote = session.remote
    @Volatile private var timeout = 0
    private val input = object : InputStream() {
        override fun read(): Int {
            val one = ByteArray(1)
            return if (read(one) < 0) -1 else one[0].toInt() and 255
        }
        override fun read(b: ByteArray, off: Int, len: Int): Int {
            bounds(b, off, len)
            return if (len == 0) 0 else session.read(b, off, len, timeout)
        }
        override fun close() = session.close()
    }
    private val output = object : OutputStream() {
        override fun write(b: Int) = write(byteArrayOf(b.toByte()))
        @Synchronized override fun write(b: ByteArray, off: Int, len: Int) {
            bounds(b, off, len)
            var cursor = off
            while (cursor < off + len) {
                val end = cursor + minOf(MAX_CHUNK, off + len - cursor)
                session.write(b.copyOfRange(cursor, end))
                cursor = end
            }
        }
        override fun close() = session.close()
    }

    private fun bounds(b: ByteArray, off: Int, len: Int) {
        if (off < 0 || len < 0 || off > b.size - len) throw IndexOutOfBoundsException()
    }

    override fun getInputStream(): InputStream = input
    override fun getOutputStream(): OutputStream = output
    override fun setSoTimeout(timeout: Int) { require(timeout >= 0); this.timeout = timeout }
    override fun getSoTimeout() = timeout
    override fun isConnected() = true
    override fun isBound() = true
    override fun isClosed() = !session.isAllowed()
    override fun isInputShutdown() = isClosed
    override fun isOutputShutdown() = isClosed
    override fun getInetAddress(): InetAddress = remote.address
    override fun getPort() = remote.port
    override fun getLocalAddress(): InetAddress = local.address
    override fun getLocalPort() = local.port
    override fun getRemoteSocketAddress() = InetSocketAddress(inetAddress, port)
    override fun getLocalSocketAddress() = InetSocketAddress(localAddress, localPort)
    override fun connect(endpoint: SocketAddress) = connect(endpoint, 0)
    override fun connect(endpoint: SocketAddress, timeout: Int) {
        if (isClosed || endpoint != remoteSocketAddress) throw SocketException("Tunnel destination mismatch")
    }
    override fun shutdownInput() = close()
    override fun shutdownOutput() = close()
    override fun close() = session.close()
}
