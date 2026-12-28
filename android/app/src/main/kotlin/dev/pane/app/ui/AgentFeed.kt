package dev.pane.app.ui

import dev.pane.app.api.AgentApproval
import dev.pane.app.api.AgentNotification
import dev.pane.app.api.PaneLanApi
import dev.pane.app.data.PaneRepository
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import java.time.Instant

private const val PULL_LIMIT = 50

/** Only the cursor is durable. Never write session or alert content to Room or preferences. */
internal data class AgentFeed(
    val recent: List<AgentNotification> = emptyList(),
    val historyIncomplete: Boolean = false,
    val more: Boolean = false,
    val unavailable: Boolean = false
) {
    suspend fun pull(client: PaneLanApi, repository: PaneRepository, host: String): AgentFeed {
        val cursor = withContext(Dispatchers.IO) { repository.cursor(host) }
        var since = cursor?.lastAckSeq ?: 0L
        var incomplete = cursor?.historyIncomplete == true
        val batch = mutableListOf<AgentNotification>()
        while (batch.size < PULL_LIMIT) {
            val page = request { client.catchUpEvents(since, it) }
            incomplete = incomplete || page.historyIncomplete
            // Suppressed rows also count, but never skip to the high watermark on a 200.
            since = page.notification?.seq ?: page.latestSeq
            batch += page.notification ?: break
        }
        val now = Instant.now()
        val eventIds = mutableSetOf<String>()
        val merged = (batch.asReversed() + recent)
            .distinctBy { it.dedupeKey }
            .filter { it.eventId == null || eventIds.add(it.eventId) }
            .filterNot { it.expired(now) }
            .take(PULL_LIMIT)
        withContext(Dispatchers.IO) {
            client.requireActive()
            repository.acknowledgeEvents(host, since, incomplete)
        }
        return AgentFeed(merged, incomplete, batch.size == PULL_LIMIT)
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
