package dev.pane.app.ui

import dev.pane.app.api.AgentApproval
import dev.pane.app.api.AgentNotification
import dev.pane.app.api.PaneLanApi
import dev.pane.app.data.PaneRepository
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.coroutines.yield
import java.time.Instant

private const val BATCH_SIZE = 32
private const val DISPLAY_LIMIT = 50

/** Only the cursor is durable. Never write session or alert content to Room or preferences. */
internal data class AgentFeed(
    val recent: List<AgentNotification> = emptyList(),
    val historyIncomplete: Boolean = false,
    val unavailable: Boolean = false,
    val ledgerReset: Boolean = false,
    private val receivedSeq: Long = 0,
    private val lastAckSeq: Long = 0
) {
    fun unreadCount(now: Instant) = recent.count { it.seq > lastAckSeq && !it.expired(now) }

    // Shares can preview the backlog and display a badge. Only opening Agents commits
    // forward progress, so leaving this connection without visiting Agents replays it.
    suspend fun pull(client: PaneLanApi, repository: PaneRepository, host: String): AgentFeed {
        val cursor = withContext(Dispatchers.IO) { repository.cursor(host) }
        val acknowledged = cursor?.lastAckSeq ?: 0L
        var since = maxOf(acknowledged, receivedSeq)
        var incomplete = historyIncomplete || cursor?.historyIncomplete == true
        var visible = recent
        val batch = ArrayList<AgentNotification>(BATCH_SIZE)
        while (true) {
            val page = request { client.catchUpEvents(since, it) }
            incomplete = incomplete || page.historyIncomplete
            val next = page.notification
            if (next == null) {
                if (page.latestSeq < since) {
                    // The 204 explicitly confirmed a new ledger. Retire the old namespace,
                    // including any previews fetched before the reset.
                    if (cursor != null && page.latestSeq < acknowledged) withContext(Dispatchers.IO) {
                        client.requireActive()
                        repository.resetEventCursor(cursor, page)
                    }
                    return AgentFeed(historyIncomplete = true, ledgerReset = true,
                        receivedSeq = page.latestSeq, lastAckSeq = minOf(acknowledged, page.latestSeq))
                }
                // Only a 204 covers suppressed rows through the server's high watermark.
                return AgentFeed(merge(batch, visible), incomplete, receivedSeq = page.latestSeq, lastAckSeq = acknowledged)
            }
            since = next.seq
            batch.add(next)
            if (batch.size == BATCH_SIZE) {
                visible = merge(batch, visible)
                batch.clear()
                yield()
            }
        }
    }

    private fun merge(batch: List<AgentNotification>, previous: List<AgentNotification>): List<AgentNotification> {
        val now = Instant.now()
        val eventIds = mutableSetOf<String>()
        return (batch.asReversed() + previous)
            .distinctBy { it.dedupeKey }
            .filter { it.eventId == null || eventIds.add(it.eventId) }
            .filterNot { it.expired(now) }
            .take(DISPLAY_LIMIT)
    }

    suspend fun acknowledge(client: PaneLanApi, repository: PaneRepository, host: String): AgentFeed {
        if (unavailable) return this
        withContext(Dispatchers.IO) {
            client.requireActive()
            repository.acknowledgeEvents(host, receivedSeq, historyIncomplete)
        }
        return copy(lastAckSeq = receivedSeq)
    }

    // Reconcile against live pending approvals. Settled requests must disappear before their TTL.
    fun reconcile(pending: List<AgentApproval>, sessionId: String? = null): AgentFeed {
        val now = Instant.now()
        return copy(recent = recent.mapNotNull { alert ->
            if (alert.category != "awaiting_approval" || (sessionId != null && alert.sessionId != sessionId))
                return@mapNotNull alert
            val id = alert.approvalId ?: alert.dedupeKey.removePrefix("approval_required_")
            val item = pending.find {
                it.sessionId == alert.sessionId && it.provider == alert.agent && it.approvalId == id
            } ?: return@mapNotNull null
            val expiry = minOf(alert.expiresAt ?: item.expiresAt, item.expiresAt)
            if (expiry <= now) null else alert.copy(expiresAt = expiry)
        })
    }
}
