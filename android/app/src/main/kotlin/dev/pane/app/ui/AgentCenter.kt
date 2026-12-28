@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import androidx.annotation.StringRes
import androidx.compose.animation.core.*
import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import kotlinx.coroutines.delay
import java.text.DateFormat
import java.time.Duration
import java.time.Instant
import java.util.Date

internal val mint = Color(0xffd6f3e9)
private val amber = Color(0xffffebc4)
internal val neutral = Color(0xffe7eeec)
private val spacing = Arrangement.spacedBy(8.dp)

@Composable internal fun localTime(at: Instant): String {
    val locale = LocalConfiguration.current.locales[0]
    val format = remember(locale) { DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT, locale) }
    return format.format(Date.from(at))
}

@Composable internal fun approvalClock(state: LanState): Instant {
    val lastExpiry = maxOf(state.approvals.maxOfOrNull { it.expiresAt } ?: Instant.EPOCH,
        if (state.agentsVisible) state.alerts.recent.mapNotNull { it.expiresAt }.maxOrNull() ?: Instant.EPOCH
        else Instant.EPOCH)
    val now by produceState(Instant.now(), lastExpiry) {
        do {
            value = Instant.now()
            if (value >= lastExpiry) break
            delay(1_000)
        } while (true)
    }
    return now
}

@Composable internal fun BadgeLabel(label: String, color: Color = neutral) {
    Surface(Modifier.widthIn(max = 180.dp), shape = RoundedCornerShape(7.dp), color = color) {
        Text(label, Modifier.padding(horizontal = 7.dp, vertical = 3.dp), maxLines = 1,
            overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.labelSmall)
    }
}

@get:StringRes
internal val AgentSession.statusLabel: Int get() = when (status) {
    "idle" -> R.string.agent_ready
    "working", "running" -> R.string.agent_active
    "waiting_approval", "awaiting_approval" -> R.string.agent_waiting
    "blocked", "waiting" -> R.string.agent_attention
    "completed", "done" -> R.string.agent_completed
    "interrupting" -> R.string.agent_interrupting
    "interrupted" -> R.string.agent_interrupted
    "failed" -> R.string.agent_failed
    "stopped" -> R.string.agent_stopped
    else -> R.string.agent_unknown
}

internal val AgentSession.statusColor get() = when {
    needsAttention -> Color(0xffba6800)
    isActive -> Color(0xff008d79)
    status == "done" || status == "completed" -> Color(0xff31814a)
    status == "failed" -> Color(0xffbc3342)
    else -> Color(0xff798985)
}

@Composable internal fun StatusDot(color: Color, pulse: Boolean, description: String) {
    val alpha = if (pulse) rememberInfiniteTransition(label = "activity").animateFloat(0.35f, 1f,
        infiniteRepeatable(tween(900), RepeatMode.Reverse), label = "pulse") else null
    Box(Modifier.size(8.dp).graphicsLayer { this.alpha = alpha?.value ?: 1f }.background(color, CircleShape)
        .semantics { contentDescription = description })
}

@Composable internal fun Chevron(expanded: Boolean) {
    Icon(Glyph.Next.image, stringResource(if (expanded) R.string.agent_collapse else R.string.agent_show_all),
        Modifier.size(19.dp).rotate(if (expanded) 90f else 0f))
}

@Composable private fun WorkspaceHeader(group: WorkspaceGroup, expanded: Boolean, toggle: () -> Unit) {
    val session = group.latest
    Surface(toggle, Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium, color = neutral) {
        Row(Modifier.padding(horizontal = 12.dp, vertical = 13.dp), horizontalArrangement = spacing,
            verticalAlignment = Alignment.CenterVertically) {
            Icon(Glyph.Folder.image, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.primary)
            Text(session.workspaceLabel.ifBlank { stringResource(R.string.agent_general) }, Modifier.weight(1f),
                style = MaterialTheme.typography.titleSmall, maxLines = 2, overflow = TextOverflow.Ellipsis)
            if (session.branch.isNotBlank()) Box(Modifier.widthIn(max = 96.dp)) {
                BadgeLabel(session.branch, Color.White)
            }
            if (group.active) StatusDot(Color(0xff008d79), true, stringResource(R.string.agent_active))
            Text(group.sessions.size.toString(), style = MaterialTheme.typography.labelMedium)
            Chevron(expanded)
        }
    }
}

@Composable private fun SessionRow(session: AgentSession, enabled: Boolean, open: () -> Unit) {
    val locale = LocalConfiguration.current.locales[0]
    val time = remember(session.updatedAt, locale) {
        val date = Date.from(session.updatedAt)
        val recent = Duration.between(session.updatedAt, Instant.now()).toHours() < 24
        if (recent) DateFormat.getTimeInstance(DateFormat.SHORT, locale).format(date)
        else DateFormat.getDateInstance(DateFormat.SHORT, locale).format(date)
    }
    Surface(open, Modifier.fillMaxWidth(), enabled = enabled, shape = MaterialTheme.shapes.medium) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = spacing) {
                StatusDot(session.statusColor, session.status == "working" || session.status == "running",
                    stringResource(session.statusLabel))
                Text(session.title.ifBlank { providerName(session.provider) }, Modifier.weight(1f),
                    style = MaterialTheme.typography.titleSmall, maxLines = 2, overflow = TextOverflow.Ellipsis)
                Text(time, style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            FlowRow(horizontalArrangement = Arrangement.spacedBy(5.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                BadgeLabel(providerName(session.provider))
                BadgeLabel(stringResource(if (session.isOrca) R.string.agent_orca else R.string.agent_direct),
                    if (session.isOrca) mint else neutral)
                if (!session.canCompose) BadgeLabel(stringResource(R.string.agent_read_only))
                if (session.modelLabel.isNotBlank()) BadgeLabel(session.modelLabel)
                if (session.resumable && session.status == "stopped") BadgeLabel(stringResource(R.string.agent_resumable), mint)
            }
            if (session.lastPreview.isNotBlank()) Text(session.lastPreview, maxLines = 2, overflow = TextOverflow.Ellipsis,
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

@Composable private fun Hint(@StringRes text: Int) {
    Text(stringResource(text), style = MaterialTheme.typography.bodyMedium,
        color = MaterialTheme.colorScheme.onSurfaceVariant)
}

@Composable internal fun AgentCenter(vm: LanViewModel, gate: AuthGate) {
    val state = vm.state
    val now = approvalClock(state)
    val pending = state.approvals.filter { it.expiresAt > now }
    val recent = state.alerts.recent.filterNot { it.expired(now) }
    val sessions = state.agents?.sessions.orEmpty()
    var expanded by remember { mutableStateOf(false) }
    var creating by remember { mutableStateOf(false) }
    var choosing by remember { mutableStateOf<String?>(null) }

    var filter by remember { mutableStateOf(SessionFilter.ALL) }
    val groups = remember(sessions, filter) { groupSessions(sessions, filter) }
    val overrides = remember(filter) { mutableStateMapOf<String, Boolean>() }
    val orca = state.agents?.orcaAvailable == true
    Column(Modifier.fillMaxSize()) {
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            BadgeLabel(stringResource(if (orca) R.string.agent_orca_connected else R.string.agent_pane_direct),
                if (orca) mint else neutral)
            Spacer(Modifier.weight(1f))
            Button({ creating = true }, enabled = !state.busy && state.agents != null) {
                Icon(Glyph.Add.image, null, Modifier.size(17.dp))
                Spacer(Modifier.width(5.dp))
                Text(stringResource(R.string.agent_new_short))
            }
        }
        Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = spacing) {
            for (option in SessionFilter.entries) {
                val count = sessions.count(option::matches)
                FilterChip(filter == option, { filter = option }, label = {
                    Text(stringResource(option.label) + if (count == 0) "" else "  $count")
                })
            }
        }
        PullToRefreshBox(state.busy, vm::refreshVisible, Modifier.weight(1f)) {
            LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(vertical = 6.dp),
                verticalArrangement = Arrangement.spacedBy(5.dp)) {
                if (pending.isNotEmpty()) {
                    item { Text(stringResource(R.string.agent_pending), style = MaterialTheme.typography.titleMedium) }
                    items(pending, key = { "approval/" + it.approvalId }) { ApprovalCard(it, now, vm, gate) }
                }
                if (recent.isNotEmpty() || state.alerts.historyIncomplete || state.alerts.unavailable) item {
                    Surface({ expanded = !expanded }, Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium,
                        color = if (state.alerts.unavailable || state.alerts.historyIncomplete) amber else mint) {
                        Row(Modifier.padding(12.dp), verticalAlignment = Alignment.CenterVertically) {
                            Text(stringResource(R.string.agent_alerts) + "  " + recent.size, Modifier.weight(1f),
                                style = MaterialTheme.typography.labelLarge)
                            Chevron(expanded)
                        }
                    }
                }
                if (expanded) {
                    if (state.alerts.historyIncomplete) item { Notice(R.string.agent_history_incomplete) }
                    if (state.alerts.unavailable) item { Hint(R.string.agent_alert_failed) }
                    items(recent, key = { "alert/" + it.dedupeKey }) { alert ->
                        AlertRow(alert, !state.busy) {
                            if (alert.sessionId != null) vm.openAgentSession(alert.sessionId) else choosing = alert.agent
                        }
                    }
                }
                if (groups.isEmpty() && state.agents != null && !state.busy) item {
                    Hint(if (sessions.isEmpty()) R.string.agent_no_sessions else R.string.agent_no_matches)
                }
                groups.forEachIndexed { index, group ->
                    val open = overrides[group.key] ?: (group.active || index == 0 || filter != SessionFilter.ALL)
                    item("group/" + group.key) {
                        WorkspaceHeader(group, open) { overrides[group.key] = !open }
                    }
                    if (open) items(group.sessions, key = { "session/" + it.sessionId }) { session ->
                        SessionRow(session, !state.busy) { vm.openAgentSession(session.sessionId) }
                    }
                }
                state.agents?.let { overview -> item { RemoteDesktopCard(overview.remoteDesktop, vm, gate) } }
            }
        }
    }
    if (creating) state.agents?.let { NewSessionSheet(vm, it) { creating = false } }
    choosing?.let { provider ->
        val choices = sessions.filter { it.provider == provider && it.source == "pane_managed" }
        AlertDialog(onDismissRequest = { choosing = null },
            title = { Text(stringResource(R.string.agent_choose_session)) },
            text = {
                Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = spacing) {
                    Hint(if (choices.isEmpty()) R.string.agent_no_sessions else R.string.agent_missing_session)
                    choices.forEach { session ->
                        OutlinedButton({
                            choosing = null
                            vm.openAgentSession(session.sessionId)
                        }, Modifier.fillMaxWidth()) { Text(session.title) }
                    }
                }
            },
            confirmButton = { TextButton({ choosing = null }) { Text(stringResource(R.string.cancel)) } })
    }
}

@Composable private fun AlertRow(alert: AgentNotification, enabled: Boolean, open: () -> Unit) {
    val label = when {
        alert.category == "awaiting_approval" -> R.string.agent_waiting
        alert.category == "completed" -> R.string.agent_completed
        alert.dedupeKey.startsWith("turn_failed_") -> R.string.agent_turn_failed
        else -> R.string.agent_reply
    }
    Surface(open, Modifier.fillMaxWidth(), enabled = enabled, color = neutral, shape = MaterialTheme.shapes.medium) {
        Row(Modifier.padding(12.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(providerName(alert.agent) + " · " + stringResource(label), style = MaterialTheme.typography.labelLarge)
                if (alert.title.isNotBlank()) Text(alert.title, maxLines = 1, overflow = TextOverflow.Ellipsis)
                if (alert.summary.isNotBlank()) Text(alert.summary, maxLines = 2, overflow = TextOverflow.Ellipsis,
                    style = MaterialTheme.typography.bodyMedium)
                Text(localTime(alert.createdAt), style = MaterialTheme.typography.bodySmall)
            }
            Icon(Glyph.Next.image, null)
        }
    }
}

@Composable private fun Notice(@StringRes label: Int) {
    Surface(Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium, color = neutral) {
        Text(stringResource(label), Modifier.padding(12.dp), style = MaterialTheme.typography.bodyMedium)
    }
}

@Composable internal fun ApprovalCard(item: AgentApproval, now: Instant, vm: LanViewModel, gate: AuthGate) {
    val seconds = (Duration.between(now, item.expiresAt).toMillis() + 999) / 1_000
    Surface(Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.large, color = amber) {
        Column(Modifier.padding(14.dp), verticalArrangement = spacing) {
            FlowRow(horizontalArrangement = spacing, verticalArrangement = spacing) {
                BadgeLabel(providerName(item.provider), Color.White)
                Text(stringResource(R.string.agent_expires, seconds / 60, seconds % 60),
                    style = MaterialTheme.typography.labelLarge, modifier = Modifier.align(Alignment.CenterVertically))
            }
            Text(item.summary, style = MaterialTheme.typography.titleMedium)
            if (vm.state.agentsVisible) {
                vm.state.agents?.sessions?.find { it.sessionId == item.sessionId }?.let { session ->
                    TextButton({ vm.openAgentSession(item.sessionId) }, enabled = !vm.state.busy) {
                        Text(session.title, Modifier.weight(1f, fill = false), maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Icon(Glyph.Next.image, null, Modifier.size(18.dp))
                    }
                }
            }
            if (item.detail.isNotBlank()) Box(Modifier.fillMaxWidth().heightIn(max = 160.dp)
                .verticalScroll(rememberScrollState())) {
                val patch = remember(item.detail) { item.detail.lineSequence().any { diffKind(it) != DiffKind.CONTEXT } }
                if (patch) DiffPreview(item.detail)
                else Text(item.detail, Modifier.horizontalScroll(rememberScrollState()), softWrap = false,
                    fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                TextButton({ vm.decideAgentApproval(item, false, gate) }, enabled = !vm.state.busy) {
                    Icon(Glyph.Lock.image, null, Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.agent_reject))
                }
                Spacer(Modifier.width(8.dp))
                Button({ vm.decideAgentApproval(item, true, gate) }, enabled = !vm.state.busy) {
                    Icon(Glyph.Lock.image, null, Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.agent_approve))
                }
            }
        }
    }
}
