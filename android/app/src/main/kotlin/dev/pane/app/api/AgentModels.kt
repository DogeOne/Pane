package dev.pane.app.api

import com.google.gson.JsonObject
import dev.pane.app.lan.Endpoint
import dev.pane.app.protocol.exactly
import dev.pane.app.protocol.string
import java.time.Instant

internal val providerSlug = Regex("[a-z0-9][a-z0-9_-]{0,31}")
internal val legacyProviders = listOf("codex", "antigravity")
private val attentionStates = setOf("waiting_approval", "awaiting_approval", "blocked", "waiting")
private val turnStates = attentionStates + setOf("working", "running")
private val messageRoles = setOf("user", "assistant", "thinking", "tool", "system")
private val messageKinds = setOf("text", "thinking", "tool", "diff", "system")
private val messageStatuses = setOf("", "running", "completed", "failed")

data class AgentSession(
    val sessionId: String, val provider: String, val title: String, val cwd: String, val status: String,
    val createdAt: Instant, val updatedAt: Instant, val writable: Boolean, val source: String,
    val workspaceId: String = "", val workspaceName: String = "", val repoName: String = "",
    val branch: String = "", val model: String = "", val effort: String = "", val permissionMode: String = "",
    val lastPreview: String = "", val resumable: Boolean = false,
    private val interruptAllowed: Boolean? = null, private val sendNowAllowed: Boolean? = null
) {
    val isOrca get() = source == "orca_chat" || source == "orca_terminal"
    val isActive get() = status in turnStates || status == "interrupting"
    val needsAttention get() = status in attentionStates
    val canInterrupt get() = source == "pane_managed" && writable && (interruptAllowed ?: (status in turnStates))
    val canSendNow get() = source == "orca_chat" && writable && sendNowAllowed != false
    val canSendDirect get() = (writable || resumable) && status != "interrupting"
    val canCompose get() = when (source) {
        "pane_managed" -> resumable || (writable && status != "stopped")
        "orca_chat" -> writable && status != "stopped"
        else -> false
    }
    val canSend get() = canCompose && canSendDirect && !isActive
    val canDrainQueue get() = canSend && (status == "idle" || status == "completed" || status == "done")
}

private fun defaultFromRole(role: String) = when (role) {
    "thinking", "tool", "system" -> role
    else -> "text"
}

data class AgentMessage(
    val id: String, val role: String, val text: String, val createdAt: Instant,
    val kind: String = defaultFromRole(role), val title: String = "", val status: String = "", val diff: String = ""
)

data class AgentWorkspace(
    val workspaceId: String, val name: String, val repo: String, val path: String, val branch: String,
    val source: String, val lastActivityAt: Instant?
)
data class AgentModelInfo(
    val id: String, val label: String, val isDefault: Boolean, val defaultEffort: String, val efforts: List<String>
)
data class AgentProviderInfo(
    val id: String, val name: String, val sources: List<String>, val defaultProvider: Boolean,
    val models: List<AgentModelInfo>
)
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
    // Bind the confirmation to a numeric LAN address. The launcher never uses the host's URI.
    val canLaunch: Boolean get() {
        val host = if (':' in hostAddress) "[$hostAddress]" else hostAddress
        return runCatching { Endpoint.parse("$host:$sunshinePort") }.isSuccess
    }
}

data class AgentsOverview(
    val capabilities: JsonObject, val remoteDesktop: RemoteDesktop, val sessions: List<AgentSession>,
    val pendingApprovals: List<AgentApproval>, val orcaAvailable: Boolean = false,
    val workspaces: List<AgentWorkspace> = emptyList(), val providers: List<AgentProviderInfo> = emptyList(),
    val supportsOptions: Boolean = orcaAvailable || workspaces.isNotEmpty() || providers.isNotEmpty()
)

data class AgentNotification(
    val seq: Long, val dedupeKey: String, val category: String, val agent: String, val sessionId: String?,
    val title: String, val summary: String, val createdAt: Instant, val expiresAt: Instant?,
    val actionable: Boolean, val eventId: String? = null, val approvalId: String? = null
) {
    fun expired(now: Instant) = category == "awaiting_approval" && expiresAt != null && expiresAt <= now
}

data class EventPage(val notification: AgentNotification?, val latestSeq: Long, val historyIncomplete: Boolean)

private fun JsonObject.provider(field: String = "provider") = string(field).also { require(it.matches(providerSlug)) }
private fun JsonObject.optional(field: String) = if (has(field)) string(field) else ""
private fun JsonObject.optionalFlag(field: String) = if (has(field)) flag(field) else null
// Empty optional Go slices may arrive as JSON null.
private fun JsonObject.array(field: String) = get(field)?.takeUnless { it.isJsonNull }?.asJsonArray
private fun JsonObject.strings(field: String) = array(field)?.map {
    require(it.isJsonPrimitive && it.asJsonPrimitive.isString)
    it.asString
}.orEmpty()

private fun JsonObject.workspace() = AgentWorkspace(
    string("workspaceId"), string("name"), optional("repo"), optional("path"), optional("branch"), string("source"),
    if (get("lastActivityAt")?.isJsonNull == false && string("lastActivityAt").isNotBlank()) utc("lastActivityAt")
    else null
)

private fun JsonObject.providerInfo() = AgentProviderInfo(
    provider("id"), string("name"), strings("sources"), optionalFlag("defaultProvider") ?: false,
    array("models")?.map { model ->
        with(model.asJsonObject) {
            AgentModelInfo(string("id"), string("label"), optionalFlag("isDefault") ?: false,
                optional("defaultEffort"), strings("efforts"))
        }
    }.orEmpty()
)

internal fun JsonObject.agentSession(expected: String? = null): AgentSession {
    val sessionId = id("sessionId")
    require(expected == null || sessionId == expected)
    val source = string("source")
    require(source in setOf("pane_managed", "cli_discovered", "orca_chat", "orca_terminal"))
    val writable = flag("writable") && (source == "pane_managed" || source == "orca_chat")
    return AgentSession(sessionId, provider(), string("title"), string("cwd"), string("status"),
        utc("createdAt"), utc("updatedAt"), writable, source, optional("workspaceId"),
        optional("workspaceName"), optional("repoName"), optional("branch"), optional("model"), optional("effort"),
        optional("permissionMode"), optional("lastPreview"), optionalFlag("resumable") == true && source == "pane_managed",
        optionalFlag("canInterrupt"), optionalFlag("canSendNow"))
}

private fun JsonObject.approvals() = getAsJsonArray("pendingApprovals").map { item ->
    with(item.asJsonObject) {
        exactly("approvalId", "sessionId", "provider", "summary", "detail", "createdAt", "expiresAt")
        AgentApproval(id("approvalId"), id("sessionId"), provider(), string("summary"), string("detail"),
            utc("createdAt"), utc("expiresAt"))
    }
}.also { require(it.distinctBy(AgentApproval::approvalId).size == it.size) }

internal fun JsonObject.overview(): AgentsOverview {
    val capabilities = getAsJsonObject("capabilities")
    require(capabilities.string("kind") == "capabilities")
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
    val workspaces = array("workspaces")?.map { it.asJsonObject.workspace() }.orEmpty()
    val providers = array("providers")?.map { it.asJsonObject.providerInfo() }.orEmpty()
    return AgentsOverview(capabilities, desktop, sessions, pending, optionalFlag("orcaAvailable") ?: false,
        workspaces, providers, has("orcaAvailable") || has("workspaces") || has("providers"))
}

internal fun JsonObject.detail(expected: String): AgentDetail {
    exactly("session", "messages", "pendingApprovals")
    val session = getAsJsonObject("session").agentSession(expected)
    val messages = getAsJsonArray("messages").map { item ->
        with(item.asJsonObject) {
            val role = string("role")
            require(role in messageRoles)
            val kind = optional("kind").ifEmpty { defaultFromRole(role) }
            require(kind in messageKinds)
            val status = optional("status")
            require(status in messageStatuses)
            AgentMessage(id("id"), role, string("text"), utc("createdAt"), kind, optional("title"), status, optional("diff"))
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
