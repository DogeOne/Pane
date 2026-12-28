@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import androidx.annotation.StringRes
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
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

private val mint = Color(0xffd6f3e9)
private val amber = Color(0xffffebc4)
private val neutral = Color(0xffe7eeec)
private val spacing = Arrangement.spacedBy(8.dp)

private fun providerName(provider: String) = if (provider == "codex") "Codex" else "Antigravity"

@Composable private fun localTime(at: Instant): String {
    val locale = LocalConfiguration.current.locales[0]
    val format = remember(locale) { DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT, locale) }
    return format.format(Date.from(at))
}

@Composable private fun approvalClock(state: LanState): Instant {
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

@Composable private fun BadgeLabel(label: String, color: Color = neutral) {
    Surface(shape = MaterialTheme.shapes.small, color = color) {
        Text(label, Modifier.padding(horizontal = 8.dp, vertical = 4.dp), style = MaterialTheme.typography.labelMedium)
    }
}

@Composable private fun SessionBadges(session: AgentSession) {
    val status = when (session.status) {
        "idle" -> R.string.agent_idle
        "running" -> R.string.agent_running
        "waiting_approval", "awaiting_approval" -> R.string.agent_waiting
        "completed" -> R.string.agent_completed
        "interrupting" -> R.string.agent_interrupting
        "interrupted" -> R.string.agent_interrupted
        "failed" -> R.string.agent_failed
        "stopped" -> R.string.agent_stopped
        else -> R.string.agent_unknown
    }
    FlowRow(horizontalArrangement = spacing, verticalArrangement = spacing) {
        BadgeLabel(providerName(session.provider))
        BadgeLabel(stringResource(status), when (status) {
            R.string.agent_waiting -> amber
            R.string.agent_failed -> MaterialTheme.colorScheme.errorContainer
            R.string.agent_running, R.string.agent_completed -> mint
            else -> neutral
        })
        BadgeLabel(stringResource(when {
            session.source == "cli_discovered" -> R.string.agent_desktop
            !session.writable -> R.string.agent_read_only
            else -> R.string.agent_managed
        }))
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

    PullToRefreshBox(state.busy, vm::refreshVisible, Modifier.fillMaxSize()) {
        LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(vertical = 12.dp),
            verticalArrangement = spacing) {
            if (pending.isNotEmpty()) {
                item { Text(stringResource(R.string.agent_pending), style = MaterialTheme.typography.titleMedium) }
                items(pending, key = { "approval/" + it.approvalId }) { ApprovalCard(it, now, vm, gate) }
            }
            item {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.agent_alerts), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                    if (recent.size > 3) TextButton({ expanded = !expanded }) {
                        Text(stringResource(if (expanded) R.string.agent_collapse else R.string.agent_show_all))
                    }
                }
            }
            if (state.alerts.historyIncomplete) item { Notice(R.string.agent_history_incomplete) }
            if (state.alerts.unavailable) item { Hint(R.string.agent_alert_failed) }
            else if (recent.isEmpty() && !state.busy) item { Hint(R.string.agent_no_alerts) }
            items(if (expanded) recent else recent.take(3), key = { "alert/" + it.dedupeKey }) { alert ->
                AlertRow(alert, !state.busy) {
                    if (alert.sessionId != null) vm.openAgentSession(alert.sessionId) else choosing = alert.agent
                }
            }
            if (state.alerts.more) item { Hint(R.string.agent_more_alerts) }
            item {
                Row(Modifier.fillMaxWidth().padding(top = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.agent_sessions), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                    Button({ creating = true }, enabled = !state.busy) {
                        Icon(Glyph.Add.image, null, Modifier.size(18.dp))
                        Spacer(Modifier.width(6.dp))
                        Text(stringResource(R.string.agent_new))
                    }
                }
            }
            if (sessions.isEmpty() && state.agents != null && !state.busy) item { Hint(R.string.agent_no_sessions) }
            items(sessions, key = { "session/" + it.sessionId }) { session ->
                Surface({ vm.openAgentSession(session.sessionId) }, Modifier.fillMaxWidth(), enabled = !state.busy,
                    shape = MaterialTheme.shapes.large) {
                    Column(Modifier.padding(14.dp), verticalArrangement = spacing) {
                        SessionBadges(session)
                        Text(session.title, style = MaterialTheme.typography.titleMedium, maxLines = 2,
                            overflow = TextOverflow.Ellipsis)
                        Text(localTime(session.updatedAt), style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant)
                    }
                }
            }
            state.agents?.let { overview ->
                item { RemoteDesktopCard(overview.remoteDesktop, vm, gate) }
            }
        }
    }
    if (creating) NewSessionDialog(vm) { creating = false }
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

@Composable private fun ApprovalCard(item: AgentApproval, now: Instant, vm: LanViewModel, gate: AuthGate) {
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
            Text(item.detail, style = MaterialTheme.typography.bodyMedium)
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                TextButton({ vm.decideAgentApproval(item, false, gate) }, enabled = !vm.state.busy) {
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

@Composable private fun NewSessionDialog(vm: LanViewModel, dismiss: () -> Unit) {
    var provider by remember { mutableStateOf(agentProviders.first()) }
    var title by remember { mutableStateOf("") }
    var cwd by remember { mutableStateOf("") }
    var prompt by remember { mutableStateOf("") }
    val enabled = !vm.state.busy
    AlertDialog(onDismissRequest = { if (enabled) dismiss() },
        title = { Text(stringResource(R.string.agent_new)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = spacing) {
                Text(stringResource(R.string.agent_provider), style = MaterialTheme.typography.labelLarge)
                FlowRow(horizontalArrangement = spacing) {
                    agentProviders.forEach { id ->
                        FilterChip(provider == id, { provider = id }, { Text(providerName(id)) }, enabled = enabled)
                    }
                }
                OutlinedTextField(title, { title = it }, Modifier.fillMaxWidth(), enabled = enabled,
                    singleLine = true, label = { Text(stringResource(R.string.agent_title)) })
                OutlinedTextField(cwd, { cwd = it }, Modifier.fillMaxWidth(), enabled = enabled,
                    singleLine = true, label = { Text(stringResource(R.string.agent_folder)) })
                OutlinedTextField(prompt, { prompt = it }, Modifier.fillMaxWidth(), enabled = enabled,
                    minLines = 3, maxLines = 6, label = { Text(stringResource(R.string.agent_prompt)) })
                if (!enabled) LinearProgressIndicator(Modifier.fillMaxWidth())
                vm.state.message?.let { Text(it.resolve(LocalContext.current), color = MaterialTheme.colorScheme.error) }
            }
        },
        confirmButton = {
            Button({ vm.createAgentSession(provider, title, cwd, prompt) }, enabled = enabled && prompt.isNotBlank()) {
                Text(stringResource(R.string.create))
            }
        },
        dismissButton = { TextButton(dismiss, enabled = enabled) { Text(stringResource(R.string.cancel)) } })
}

@Composable internal fun AgentSessionScreen(vm: LanViewModel, gate: AuthGate) {
    val state = vm.state
    val detail = state.agentDetail ?: return
    val session = detail.session
    val now = approvalClock(state)
    val pending = detail.pendingApprovals.filter { it.expiresAt > now }
    val list = rememberLazyListState()
    LaunchedEffect(pending.firstOrNull()?.approvalId) {
        if (pending.isNotEmpty()) list.scrollToItem(0)
    }
    Column(Modifier.fillMaxSize().imePadding(), verticalArrangement = spacing) {
        SessionBadges(session)
        if (session.cwd.isNotBlank()) Text(session.cwd, style = MaterialTheme.typography.bodySmall,
            maxLines = 2, overflow = TextOverflow.Ellipsis)
        PullToRefreshBox(state.busy, vm::refreshVisible, Modifier.fillMaxWidth().weight(1f)) {
            LazyColumn(Modifier.fillMaxSize(), state = list, reverseLayout = true,
                contentPadding = PaddingValues(vertical = 8.dp), verticalArrangement = Arrangement.spacedBy(10.dp, Alignment.Bottom)) {
                items(pending, key = { "approval/" + it.approvalId }) { ApprovalCard(it, now, vm, gate) }
                items(detail.messages.asReversed(), key = { "message/" + it.id }) { MessageBubble(it) }
                if (session.writable && detail.messages.isEmpty() && !state.busy) item { Hint(R.string.agent_empty_chat) }
            }
        }
        if (session.writable) Composer(session, vm, list)
        else Notice(if (session.source == "cli_discovered") R.string.agent_desktop_notice else R.string.agent_stopped_notice)
    }
}

@Composable private fun MessageBubble(message: AgentMessage) {
    val user = message.role == "user"
    val label = when (message.role) {
        "user" -> R.string.agent_you
        "assistant" -> R.string.agent_assistant
        "tool" -> R.string.agent_tool
        else -> R.string.agent_system
    }
    Box(Modifier.fillMaxWidth(), contentAlignment = if (user) Alignment.CenterEnd else Alignment.CenterStart) {
        Surface(Modifier.fillMaxWidth(0.92f), shape = MaterialTheme.shapes.large,
            color = if (user) mint else if (message.role == "assistant") Color.White else neutral) {
            Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Text(stringResource(label) + " · " + localTime(message.createdAt), style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(message.text, style = MaterialTheme.typography.bodyMedium)
            }
        }
    }
}

@Composable private fun Composer(session: AgentSession, vm: LanViewModel, list: LazyListState) {
    var text by remember(session.sessionId) { mutableStateOf("") }
    Row(Modifier.fillMaxWidth().padding(bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        OutlinedTextField(text, { text = it }, Modifier.weight(1f), enabled = !vm.state.busy,
            maxLines = 4, label = { Text(stringResource(R.string.agent_message)) })
        Spacer(Modifier.width(6.dp))
        Column {
            if (session.status == "running") TextButton(vm::interruptAgentSession, enabled = !vm.state.busy) {
                Text(stringResource(R.string.agent_interrupt), color = MaterialTheme.colorScheme.error)
            }
            Button({ vm.sendAgentMessage(text) { text = ""; list.requestScrollToItem(0) } },
                enabled = !vm.state.busy && session.canSend && text.isNotBlank()) {
                Text(stringResource(R.string.agent_send))
            }
        }
    }
}
