package dev.pane.app.api

import dev.pane.app.transport.InvalidResponse
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import java.time.Instant

/** The PC grants 120 seconds. Keep a monotonic safety margin even with a slow phone clock. */
internal class GrantRenewal(private val startedMs: Long, private val expiresAt: Instant) {
    fun due(elapsedMs: Long, wall: Instant) =
        elapsedMs - startedMs >= 90_000L || wall.plusSeconds(15) >= expiresAt
}

/** One operation owns this grant. A new capability must still refer to the original file. */
internal class FileGrant(private var current: Entry, private val renew: (suspend () -> Entry)?) {
    private fun nowMs() = System.nanoTime() / 1_000_000
    private var deadline = GrantRenewal(nowMs(), current.expiresAt)

    private suspend fun replace(resolve: suspend () -> Entry) {
        currentCoroutineContext().ensureActive()
        val start = nowMs()
        val next = resolve()
        if (next.directory != current.directory || next.version != current.version || next.name != current.name)
            throw MediaVersionMismatchException()
        if (next.fileId == current.fileId) throw InvalidResponse("Grant was not renewed")
        current = next
        // A newly issued grant already near expiry indicates clock skew. Use its monotonic
        // lifetime in that case, so a fast phone clock doesn't trigger a stat for every chunk.
        val expiry = next.expiresAt.takeIf { it > Instant.now().plusSeconds(15) } ?: Instant.MAX
        deadline = GrantRenewal(start, expiry)
    }

    suspend fun <T> withId(block: suspend (String) -> T): T {
        if (renew == null) return block(current.fileId)
        if (deadline.due(nowMs(), Instant.now())) replace(renew)
        return try {
            block(current.fileId)
        } catch (e: LanFailure) {
            // Retry only an authenticated, explicit expiry. Never replay an ambiguous mutation.
            if (!e.fileIdExpired) throw e
            replace(renew)
            block(current.fileId)
        }
    }
}
