package dev.pane.app.lan

import dev.pane.app.netguard.Prefix
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.HostTrust
import dev.pane.app.transport.tls
import kotlinx.coroutines.*
import org.bouncycastle.jsse.BCSSLSocket
import java.io.IOException
import java.net.Inet4Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Proxy
import java.net.Socket
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import javax.net.ssl.SSLSocket
import javax.net.ssl.SSLSocketFactory
import kotlin.coroutines.resume
import kotlin.math.abs

/** A single physical link. The binding and loss subscription must refer to the same network. */
internal class SweepLink(
    val prefixes: List<Prefix>,
    val bind: (Socket) -> Unit,
    val watchLoss: (() -> Unit) -> AutoCloseable
)

internal data class SweepResult(val endpoint: Endpoint? = null, val exhausted: Boolean = false)

/** A late mDNS hint may move a candidate forward, but cannot bypass its full pin check. */
internal class SweepQueue {
    private var planned = emptyList<Endpoint>()
    private val pending = ArrayDeque<Endpoint>()

    @Synchronized fun load(targets: List<Endpoint>) {
        planned = targets
        pending.addAll(targets)
    }

    @Synchronized fun prioritize(peer: Endpoint): Boolean {
        if (peer !in planned) return false
        if (pending.remove(peer)) pending.addFirst(peer)
        return true // Already in flight or checked is also covered.
    }

    @Synchronized fun next() = pending.removeFirstOrNull()
}

private fun InetAddress.sweepable() = this is Inet4Address && isLanHint() && !isLinkLocalAddress

/** Pick just one on-link block, even on a multi-homed phone. Never expand the budget beyond /24. */
internal fun sweepPlan(links: List<SweepLink>, previous: Endpoint): Pair<SweepLink, List<Endpoint>>? {
    val own = links.flatMap { it.prefixes }.map { it.address }.toSet()
    val prefixes = links.flatMap { link -> link.prefixes.map { link to it } }
        .filter { (_, prefix) -> prefix.address.sweepable() && prefix.bits in 1..30 }
    val saved = previous.address.takeIf { it.sweepable() }
    val (link, prefix) = prefixes.firstOrNull { (_, p) -> saved != null && p.matches(saved) }
        ?: prefixes.firstOrNull() ?: return null
    val sameSubnet = saved?.takeIf(prefix::matches)
    val center = sameSubnet ?: prefix.address
    val bytes = center.address
    val octet = bytes.last().toInt() and 255
    val size = 1 shl (32 - maxOf(24, prefix.bits))
    val base = octet / size * size
    val targets = (base + 1 until base + size - 1).sortedBy {
        val distance = abs(it - octet)
        // Without a previous neighbor, split the first 24 probes between nearby hosts and low DHCP leases.
        if (sameSubnet != null || distance <= 6) distance else 256 + it
    }.mapNotNull {
        bytes[3] = it.toByte()
        val ip = InetAddress.getByAddress(bytes)
        if (ip in own || ip == previous.address) null else Endpoint(ip, previous.port)
    }
    return link to targets
}

/** One foreground rediscovery, using only the pairing's business port and full leaf SPKI. */
internal class LanSubnetSweep(
    private val permission: LocalNetworkPermissionController,
    private val links: () -> List<SweepLink>,
    private val socket: () -> Socket = { Socket(Proxy.NO_PROXY) }
) {
    suspend fun find(
        previous: Endpoint, phone: DeviceIdentity, pin: String, queue: SweepQueue = SweepQueue(),
        onVerified: (ByteArray) -> Unit = {}
    ): SweepResult {
        if (permission.grant() == null) return SweepResult()
        val attempted = AtomicBoolean()
        return withContext(Dispatchers.IO) {
            withTimeoutOrNull(3500L) {
                val (link, targets) = sweepPlan(links(), previous) ?: return@withTimeoutOrNull SweepResult()
                if (targets.isEmpty()) return@withTimeoutOrNull SweepResult()
                val result = CompletableDeferred<SweepResult>()
                val factory by lazy { tls(phone, HostTrust(pin)).socketFactory }
                queue.load(targets)
                val workers = minOf(24, targets.size)
                val remaining = AtomicInteger(workers)
                fun stop() { result.complete(SweepResult()) }
                permission.observe { if (permission.grant() == null) stop() }.use {
                    link.watchLoss(::stop).use {
                        try {
                            repeat(workers) {
                                launch {
                                    while (isActive && !result.isCompleted) {
                                        val peer = queue.next() ?: break
                                        if (permission.grant() == null) {
                                            stop()
                                            break
                                        }
                                        if (probe(link, peer, attempted, onVerified) { factory }) {
                                            result.complete(SweepResult(peer))
                                        }
                                    }
                                    if (remaining.decrementAndGet() == 0) {
                                        result.complete(SweepResult(exhausted = attempted.get()))
                                    }
                                }
                            }
                            result.await()
                        } finally {
                            coroutineContext.cancelChildren()
                        }
                    }
                }
            } ?: SweepResult(exhausted = attempted.get())
        }
    }

    // Closing the raw socket interrupts both connect and a blocked BCJSSE handshake on cancellation.
    // Keep the TCP connection for stage B. No application bytes or pairing secret are sent.
    private suspend fun probe(
        link: SweepLink, peer: Endpoint, attempted: AtomicBoolean, onVerified: (ByteArray) -> Unit,
        factory: () -> SSLSocketFactory
    ): Boolean = suspendCancellableCoroutine { continuation ->
        val matched = try {
            socket().use { raw ->
                continuation.invokeOnCancellation { runCatching { raw.close() } }
                if (!continuation.isActive || permission.grant() == null) return@use false
                link.bind(raw)
                if (!continuation.isActive || permission.grant() == null) return@use false
                attempted.set(true)
                raw.connect(InetSocketAddress(peer.address, peer.port), 250)
                if (!continuation.isActive || permission.grant() == null) return@use false
                raw.soTimeout = 1500
                val secure = factory().createSocket(raw, peer.address.hostAddress, peer.port, true) as SSLSocket
                secure.use {
                    it.enabledProtocols = arrayOf("TLSv1.3")
                    val bc = it as BCSSLSocket
                    bc.parameters = bc.parameters.apply { applicationProtocols = arrayOf("h2") }
                    it.startHandshake()
                    val matched = bc.applicationProtocol == "h2" && it.session.protocol == "TLSv1.3" &&
                        !it.session.localCertificates.isNullOrEmpty()
                    if (matched && continuation.isActive) onVerified(it.session.peerCertificates.first().publicKey.encoded)
                    matched
                }
            }
        } catch (_: IOException) {
            // Includes wrong pins and non-TLS listeners. A candidate is never a trusted session.
            false
        } catch (_: SecurityException) {
            false
        }
        continuation.resume(matched)
    }
}
