package dev.pane.app.ui

import android.content.Context
import androidx.annotation.StringRes
import androidx.core.content.edit
import dev.pane.app.R
import dev.pane.app.api.*

internal fun providerName(provider: String) = when (provider) {
    "codex" -> "Codex"
    "antigravity" -> "Antigravity"
    "copilot" -> "GitHub Copilot"
    "dsh" -> "DeepSeek Harness"
    "claude" -> "Claude"
    else -> provider.replaceFirstChar { it.uppercase() }
}

internal val AgentSession.workspaceLabel get() = listOf(repoName, workspaceName)
    .filter(String::isNotBlank).distinct().joinToString(" / ").ifBlank {
        cwd.trimEnd('/', '\\').substringAfterLast('/').substringAfterLast('\\').ifBlank { workspaceId }
    }
internal val AgentSession.modelLabel get() = listOf(model, effort).filter(String::isNotBlank).joinToString(" · ")

internal enum class SessionFilter(@get:StringRes val label: Int) {
    ALL(R.string.agent_all), ACTIVE(R.string.agent_active), ATTENTION(R.string.agent_attention),
    ORCA(R.string.agent_orca), DIRECT(R.string.agent_direct);

    fun matches(session: AgentSession) = when (this) {
        ALL -> true
        ACTIVE -> session.isActive
        ATTENTION -> session.needsAttention
        ORCA -> session.isOrca
        DIRECT -> !session.isOrca
    }
}

internal data class WorkspaceGroup(val key: String, val sessions: List<AgentSession>) {
    val attention = sessions.any { it.needsAttention }
    val active = sessions.any { it.isActive }
    val latest = sessions.first()
}

internal fun groupSessions(sessions: List<AgentSession>, filter: SessionFilter): List<WorkspaceGroup> =
    sessions.filter(filter::matches)
        .groupBy { it.workspaceId.ifBlank { it.cwd.ifBlank { it.repoName } } }
        .map { (key, rows) -> WorkspaceGroup(key, rows.sortedByDescending { it.updatedAt }) }
        .sortedWith(compareByDescending<WorkspaceGroup> { it.attention }
            .thenByDescending { it.active }.thenByDescending { it.latest.updatedAt })

private const val PREFS = "agent_session_options"
internal val permissionModes = mapOf("on-request" to R.string.agent_ask,
    "workspace-write" to R.string.agent_auto, "read-only" to R.string.agent_read_only)

// Only selector IDs are durable. Never save prompts, titles, or custom paths.
internal data class AgentOptions(
    val source: String = "orca", val workspaceId: String = "", val provider: String = "",
    val model: String = "", val effort: String = "", val permissionMode: String = "on-request"
) {
    companion object {
        fun load(context: Context): AgentOptions {
            val prefs = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            fun value(key: String, fallback: String = "") = prefs.getString(key, fallback) ?: fallback
            return AgentOptions(value("source", "orca"), value("workspaceId"), value("provider"),
                value("model"), value("effort"), value("permissionMode", "on-request"))
        }
    }

    fun save(context: Context) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit {
            putString("source", source)
            putString("workspaceId", workspaceId)
            putString("provider", provider)
            putString("model", model)
            putString("effort", effort)
            putString("permissionMode", permissionMode)
        }
    }
}

internal class AgentChoices(overview: AgentsOverview, shares: List<Share>, requested: AgentOptions) {
    val source = if (overview.orcaAvailable && requested.source == "orca") "orca" else "direct"
    val workspaces: List<AgentWorkspace> = if (source == "orca") overview.workspaces.filter { it.source == "orca" } else buildList {
        addAll(overview.workspaces.filter { it.source == "share" || it.source == "recent" || it.source == "direct" })
        // The host deduplicates workspaces by path, preferring an Orca worktree
        // over the same shared directory. Direct still resolves its share ID.
        if (overview.supportsOptions) {
            val ids = mapTo(mutableSetOf()) { it.workspaceId }
            for (share in shares) {
                val id = "share_" + share.id
                if (share.browse && id !in ids && share.id !in ids) {
                    add(AgentWorkspace(id, share.id, "", "", "", "share", null))
                }
            }
        }
    }
    val workspace = workspaces.find { it.workspaceId == requested.workspaceId } ?: workspaces.firstOrNull()
    val providers = if (source == "direct" && overview.providers.isEmpty()) {
        legacyProviders.map { AgentProviderInfo(it, providerName(it), listOf(source), it == "codex", emptyList()) }
    } else overview.providers.filter { source in it.sources }
    val provider = providers.find { it.id == requested.provider }
        ?: providers.find { it.defaultProvider } ?: providers.firstOrNull()
    val models = provider?.models.orEmpty()
    val model = models.find { it.id == requested.model }
        ?: models.find { it.isDefault } ?: models.firstOrNull()
    val effort = model?.let {
        listOf(requested.effort, it.defaultEffort).firstOrNull(it.efforts::contains)
            ?: it.efforts.firstOrNull()
    }.orEmpty()
    val askOnly = source == "direct" && provider?.id == "antigravity"
    val selected = AgentOptions(source, workspace?.workspaceId.orEmpty(), provider?.id.orEmpty(), model?.id.orEmpty(),
        effort, requested.permissionMode.takeIf { !askOnly && it in permissionModes } ?: "on-request")
}
