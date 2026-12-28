package dev.pane.app.api

import com.google.gson.JsonObject
import dev.pane.app.lan.Endpoint
import dev.pane.app.protocol.exactly
import dev.pane.app.protocol.string
import java.time.Instant

internal val agentProviders = listOf("codex", "antigravity")

data class AgentSession(
    val sessionId: String, val provider: String, val title: String, val cwd: String, val status: String,
    val createdAt: Instant, val updatedAt: Instant, val writable: Boolean, val source: String
) {
    val active get() = status == "running" || status == "waiting_approval" ||
        status == "awaiting_approval" || status == "interrupting"
    val canSend get() = writable && status in setOf("idle", "completed", "interrupted", "failed")
}

data class AgentMessage(val id: String, val role: String, val text: String, val createdAt: Instant)
data class AgentApproval(
    val approvalId: String, val sessionId: String, val provider: String, val summary: String,
    val detail: String, val createdAt: Instant, val expiresAt: Instant
)
data class AgentDecision(val approvalId: String, val status: String)
data class AgentDetail(
    val session: AgentSession, val messages: List<AgentMessage>, val pendingApprovals: List<AgentApproval>
)

data class RemoteDesktop(
    val sunshineInstalled: Boolean, val sunshineRunning: Boolean, val sunshinePort: Int,
    val hostAddress: String, val moonlightUri: String
) {
    // This is the only external URI allowed from the host. Never pass arbitrary schemes,
    // credentials, paths or query strings to another application.
    val canLaunch: Boolean get() {
        val host = if (':' in hostAddress) "[$hostAddress]" else hostAddress
        return moonlightUri == "moonlight://$host" &&
            runCatching { Endpoint.parse("$host:$sunshinePort") }.isSuccess
    }
}

data class AgentsOverview(
    val capabilities: JsonObject, val remoteDesktop: RemoteDesktop, val sessions: List<AgentSession>,
    val pendingApprovals: List<AgentApproval>
)

data class AgentNotification(
    val seq: Long, val dedupeKey: String, val category: String, val agent: String, val sessionId: String?,
    val title: String, val summary: String, val createdAt: Instant, val expiresAt: Instant?,
    val actionable: Boolean, val eventId: String? = null, val approvalId: String? = null
) {
    fun expired(now: Instant) = category == "awaiting_approval" && expiresAt != null && expiresAt <= now
}

data class EventPage(val notification: AgentNotification?, val latestSeq: Long, val historyIncomplete: Boolean)

private fun JsonObject.provider(field: String = "provider") = string(field).also { require(it in agentProviders) }

internal fun JsonObject.agentSession(expected: String? = null): AgentSession {
    exactly("sessionId", "provider", "title", "cwd", "status", "createdAt", "updatedAt", "writable", "source")
    val sessionId = id("sessionId")
    require(expected == null || sessionId == expected)
    val source = string("source")
    require(source == "pane_managed" || source == "cli_discovered")
    return AgentSession(sessionId, provider(), string("title"), string("cwd"), string("status"),
        utc("createdAt"), utc("updatedAt"), flag("writable") && source == "pane_managed", source)
}

private fun JsonObject.approvals() = getAsJsonArray("pendingApprovals").map { item ->
    with(item.asJsonObject) {
        exactly("approvalId", "sessionId", "provider", "summary", "detail", "createdAt", "expiresAt")
        AgentApproval(id("approvalId"), id("sessionId"), provider(), string("summary"), string("detail"),
            utc("createdAt"), utc("expiresAt"))
    }
}.also { require(it.distinctBy(AgentApproval::approvalId).size == it.size) }

internal fun JsonObject.overview(): AgentsOverview {
    exactly("capabilities", "remoteDesktop", "sessions", "pendingApprovals")
    val capabilities = getAsJsonObject("capabilities")
    require(capabilities.string("kind") == "capabilities" && agentProviders.all { capabilities[it].isJsonObject })
    val desktop = with(getAsJsonObject("remoteDesktop")) {
        exactly("sunshineInstalled", "sunshineRunning", "sunshinePort", "hostAddress", "moonlightUri")
        RemoteDesktop(flag("sunshineInstalled"), flag("sunshineRunning"),
            number("sunshinePort").also { require(it in 1..65535) }.toInt(), string("hostAddress"), string("moonlightUri"))
    }
    val sessions = getAsJsonArray("sessions").map { it.asJsonObject.agentSession() }
    require(sessions.distinctBy(AgentSession::sessionId).size == sessions.size)
    val pending = approvals()
    require(pending.all { item ->
        sessions.any { it.sessionId == item.sessionId && it.provider == item.provider && it.writable }
    })
    return AgentsOverview(capabilities, desktop, sessions, pending)
}

internal fun JsonObject.detail(expected: String): AgentDetail {
    exactly("session", "messages", "pendingApprovals")
    val session = getAsJsonObject("session").agentSession(expected)
    val messages = getAsJsonArray("messages").map { item ->
        with(item.asJsonObject) {
            exactly("id", "role", "text", "createdAt")
            AgentMessage(id("id"), string("role"), string("text"), utc("createdAt"))
        }
    }
    require(messages.distinctBy(AgentMessage::id).size == messages.size)
    val pending = approvals()
    require(pending.all { session.writable && it.sessionId == expected && it.provider == session.provider })
    return AgentDetail(session, messages, pending)
}

internal fun JsonObject.notification(): AgentNotification {
    require(string("kind") == "notification")
    val enriched = has("category")
    val category = string(if (enriched) "category" else "eventType")
    require(category in setOf("completed", "awaiting_reply", "awaiting_approval"))
    val seq = number("seq")
    val key = id("dedupeKey")
    val agent = provider("agent")
    if (enriched) {
        val fields = setOf("kind", "seq", "dedupeKey", "category", "agent", "sessionId", "title",
            "summary", "createdAt", "actionable")
        require(keySet() == fields || keySet() == fields + "expiresAt")
        return AgentNotification(seq, key, category, agent, id("sessionId"), string("title"), string("summary"),
            utc("createdAt"), if (has("expiresAt")) utc("expiresAt") else null, flag("actionable"))
    }

    // The v1 direct ledger carries an approvalRef only for approvals. A turn key alone
    // cannot identify a session, so do not guess where to navigate for other events.
    val fields = setOf("kind", "seq", "eventId", "agent", "occurredAt", "dedupeKey", "eventType",
        "delivery", "thirdPartyPush", "signalingRelay")
    val approval = category == "awaiting_approval"
    require(keySet() == if (approval) fields + "approvalRef" else fields)
    require(string("delivery") == "direct_only" && !flag("thirdPartyPush") && !flag("signalingRelay"))
    val ref = if (approval) getAsJsonObject("approvalRef").apply {
        exactly("agentInstance", "sessionId", "turnId", "approvalId", "version", "expiresAt")
        id("agentInstance")
        id("turnId")
        require(number("version") > 0)
    } else null
    return AgentNotification(seq, key, category, agent, ref?.id("sessionId"), "", "", utc("occurredAt"),
        ref?.utc("expiresAt"), approval, id("eventId"), ref?.id("approvalId"))
}
