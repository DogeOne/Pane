package dev.pane.app.transport

/** Transient offsets only. Signed nonces and issuance times belong to RemoteEndpointStore. */
internal class RelayCursors {
    // Channels rotate every five minutes. Bound retained origins and inactive channels.
    private val origins = LinkedHashMap<String, Origin>(16, .75f, true)

    @Synchronized fun origin(url: String): Origin {
        val current = origins.getOrPut(url) { Origin() }
        if (origins.size > 32) origins.remove(origins.keys.first())
        return current
    }

    data class Poll(val after: Long, val boot: String?, val generation: Long)

    class Origin {
        private var boot: String? = null
        private var generation = 0L
        private val offsets = LinkedHashMap<String, Long>(32, .75f, true)
        private val retryAt = mutableMapOf<String, Long>()

        @Synchronized fun begin(channel: String, nowMs: Long): Poll? {
            if (nowMs < (retryAt[channel] ?: Long.MIN_VALUE)) return null
            retryAt.remove(channel)
            val after = offsets.getOrPut(channel) { 0L }
            if (offsets.size > 256) {
                val oldest = offsets.keys.first()
                offsets.remove(oldest)
                retryAt.remove(oldest)
            }
            return Poll(after, boot, generation)
        }

        @Synchronized fun throttle(channel: String, untilMs: Long) {
            retryAt[channel] = maxOf(untilMs, retryAt[channel] ?: Long.MIN_VALUE)
        }

        private fun sameBoot(poll: Poll, received: String?): Boolean {
            // A late sibling cannot roll the relay back to the old boot ID.
            if (poll.generation != generation) return false
            if (received == null || received == boot) return true
            val changed = boot != null
            boot = received
            if (changed) {
                generation++
                offsets.clear()
            }
            return !changed
        }

        /** False requests one immediate read from the current generation. */
        @Synchronized fun received(channel: String, poll: Poll, batch: SignalBoxBatch): Boolean {
            if (!sameBoot(poll, batch.boot)) return false
            offsets[channel] = maxOf(offsets[channel] ?: 0L, batch.nextAfter)
            return true
        }

        /** Only skip our own query when contiguous. Read gaps before long-polling. */
        @Synchronized fun posted(channel: String, poll: Poll, receipt: SignalReceipt): Boolean {
            if (!sameBoot(poll, receipt.boot)) return true
            if (receipt.seq < poll.after) {
                offsets[channel] = 0L
                return true
            }
            if (receipt.seq > poll.after + 1) return true
            offsets[channel] = maxOf(offsets[channel] ?: 0L, receipt.seq)
            return false
        }
    }
}
