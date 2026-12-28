@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.*
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import kotlinx.coroutines.launch

@Composable internal fun AgentSessionHeader(vm: LanViewModel) {
    val session = vm.state.agentDetail?.session ?: return
    var info by remember { mutableStateOf(false) }
    val live = vm.state.agentLive
    Row(Modifier.fillMaxWidth().padding(vertical = 5.dp), verticalAlignment = Alignment.CenterVertically) {
        GlyphButton(Glyph.Back, R.string.back, click = vm::back)
        Surface({ info = true }, Modifier.weight(1f), color = Color.Transparent, shape = MaterialTheme.shapes.medium) {
            Column(Modifier.padding(5.dp), verticalArrangement = Arrangement.spacedBy(3.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(7.dp)) {
                    Text(session.title.ifBlank { providerName(session.provider) }, Modifier.weight(1f),
                        maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleMedium)
                    BadgeLabel(stringResource(session.statusLabel), session.statusColor.copy(alpha = 0.14f))
                    StatusDot(if (live) Color(0xff008d79) else Color.Gray, live,
                        stringResource(if (live) R.string.agent_live else R.string.agent_polling))
                    Icon(Glyph.Next.image, stringResource(R.string.agent_info), Modifier.size(15.dp))
                }
                Text(listOf(session.workspaceLabel, session.branch, providerName(session.provider), session.modelLabel)
                    .filter(String::isNotBlank).joinToString(" · "), maxLines = 1, overflow = TextOverflow.Ellipsis,
                    style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
    }
    if (info) SessionInfo(session) { info = false }
}

@Composable internal fun AgentSessionScreen(vm: LanViewModel, gate: AuthGate) {
    val state = vm.state
    val detail = state.agentDetail ?: return
    val now = approvalClock(state)
    val pending = detail.pendingApprovals.filter { it.expiresAt > now }
    val list = rememberLazyListState()
    val scope = rememberCoroutineScope()
    // In reverse layout item zero is the bottom. Keep the previous key in view
    // when reading history, including when new messages are inserted above it.
    val following = !list.canScrollBackward
    LaunchedEffect(detail.messages.lastOrNull(), pending) {
        if (following && !list.isScrollInProgress) list.scrollToItem(0)
    }
    Column(Modifier.fillMaxSize().imePadding()) {
        PullToRefreshBox(state.busy, vm::refreshVisible, Modifier.fillMaxWidth().weight(1f)) {
            LazyColumn(Modifier.fillMaxSize(), state = list, reverseLayout = true,
                contentPadding = PaddingValues(vertical = 8.dp),
                verticalArrangement = Arrangement.spacedBy(9.dp, Alignment.Bottom)) {
                items(pending, key = { "approval/" + it.approvalId }) { ApprovalCard(it, now, vm, gate) }
                items(detail.messages.asReversed(), key = { "message/" + it.id }) { MessageCard(it) }
                if (detail.messages.isEmpty() && !state.busy) item {
                    Text(stringResource(R.string.agent_empty_chat), style = MaterialTheme.typography.bodySmall)
                }
            }
            if (!following) SmallFloatingActionButton({ scope.launch { list.animateScrollToItem(0) } },
                Modifier.align(Alignment.BottomEnd).padding(12.dp), shape = CircleShape, containerColor = mint) {
                Icon(Glyph.Down.image, stringResource(R.string.agent_bottom))
            }
        }
        QueuedPrompts(vm)
        if (detail.session.canCompose) Composer(detail.session, vm, list)
        else Surface(Modifier.fillMaxWidth().padding(bottom = 8.dp), color = neutral, shape = MaterialTheme.shapes.medium) {
            Text(stringResource(if (detail.session.status == "stopped") R.string.agent_stopped_notice
                else R.string.agent_read_only_notice), Modifier.padding(12.dp), style = MaterialTheme.typography.bodySmall)
        }
    }
}

@Composable private fun MessageCard(message: AgentMessage) {
    val type = when {
        message.kind == "diff" || message.diff.isNotBlank() -> "diff"
        message.kind == "thinking" || message.role == "thinking" -> "thinking"
        message.kind == "tool" || message.role == "tool" -> "tool"
        else -> message.role
    }
    if (type in listOf("diff", "thinking", "tool")) {
        ExpandableMessage(message, type)
        return
    }
    val user = type == "user"
    val assistant = type == "assistant"
    Box(Modifier.fillMaxWidth(), contentAlignment = if (user) Alignment.CenterEnd else Alignment.CenterStart) {
        Surface(if (user) Modifier.fillMaxWidth(0.86f) else Modifier.fillMaxWidth(),
            shape = if (user) RoundedCornerShape(18.dp, 18.dp, 4.dp, 18.dp) else MaterialTheme.shapes.large,
            color = if (user) mint else if (assistant) Color.White else neutral) {
            Column(Modifier.padding(horizontal = 13.dp).padding(bottom = 12.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    val label = if (user) R.string.agent_you else if (assistant) R.string.agent_assistant else R.string.agent_system
                    Text(stringResource(label) + " · " + localTime(message.createdAt), Modifier.weight(1f),
                        style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    CopyAction(message.text)
                }
                if (assistant) AgentMarkdown(message.text)
                else Text(message.text, style = MaterialTheme.typography.bodyMedium)
            }
        }
    }
}

@Composable private fun ExpandableMessage(message: AgentMessage, type: String) {
    var expanded by rememberSaveable(message.id) { mutableStateOf(false) }
    val content = message.diff.ifBlank { message.text }
    val title = when (type) {
        "thinking" -> stringResource(R.string.agent_thinking)
        "diff" -> message.title.ifBlank { stringResource(R.string.agent_diff) }
        else -> message.title.ifBlank {
            message.text.lineSequence().firstOrNull().orEmpty().ifBlank { stringResource(R.string.agent_tool) }
        }
    }
    Surface(Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium, color = neutral) {
        Column {
            Surface({ expanded = !expanded }, Modifier.fillMaxWidth(), color = Color.Transparent) {
                Row(Modifier.padding(12.dp), verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    val glyph = when (type) {
                        "diff" -> Glyph.File
                        "tool" -> Glyph.Terminal
                        else -> Glyph.More
                    }
                    Icon(glyph.image, null, Modifier.size(18.dp))
                    Column(Modifier.weight(1f)) {
                        Text(title, style = MaterialTheme.typography.labelLarge, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        if (type == "thinking" && !expanded) Text(content, maxLines = 1, overflow = TextOverflow.Ellipsis,
                            style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    }
                    if (type == "diff") {
                        val counts = remember(content) { diffSummary(content) }
                        Text("+${counts.additions}", color = Color(0xff12613e), style = MaterialTheme.typography.labelMedium)
                        Text("-${counts.removals}", color = Color(0xff9e2132), style = MaterialTheme.typography.labelMedium)
                    }
                    when (message.status) {
                        "running" -> CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                        "completed" -> Icon(Glyph.Check.image, stringResource(R.string.agent_completed),
                            Modifier.size(18.dp), tint = Color(0xff12613e))
                        "failed" -> Icon(Glyph.Close.image, stringResource(R.string.agent_failed),
                            Modifier.size(18.dp), tint = MaterialTheme.colorScheme.error)
                    }
                    Chevron(expanded)
                }
            }
            if (expanded) when (type) {
                "diff" -> {
                    if (message.text.isNotBlank() && message.text != content) {
                        Text(message.text, Modifier.padding(horizontal = 12.dp).padding(bottom = 12.dp),
                            style = MaterialTheme.typography.bodyMedium)
                    }
                    DiffPreview(content)
                    CopyAction(content)
                }
                "tool" -> CodePanel(content, title)
                else -> Text(content, Modifier.padding(horizontal = 12.dp).padding(bottom = 12.dp),
                    style = MaterialTheme.typography.bodyMedium)
            }
        }
    }
}

@Composable private fun QueuedPrompts(vm: LanViewModel) {
    val state = vm.state
    if (state.queuedPrompts.isEmpty()) return
    LazyRow(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(5.dp)) {
        items(state.queuedPrompts, key = { it.key }) { item ->
            Surface(shape = MaterialTheme.shapes.medium, color = neutral) {
                Row(Modifier.padding(start = 10.dp), verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    Text(stringResource(R.string.agent_queued), style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.primary)
                    Text(item.text, Modifier.widthIn(max = 152.dp), style = MaterialTheme.typography.bodySmall,
                        maxLines = 1, overflow = TextOverflow.Ellipsis)
                    if (item.attempted && !state.busy && state.agentDetail?.session?.canDrainQueue == true) {
                        TextButton({ vm.dispatchQueued(retry = true) }) { Text(stringResource(R.string.agent_retry)) }
                    }
                    GlyphButton(Glyph.Close, R.string.agent_cancel_queue, enabled = !state.busy) { vm.cancelQueued(item.key) }
                }
            }
        }
    }
}

@Composable private fun Composer(session: AgentSession, vm: LanViewModel, list: LazyListState) {
    var text by remember(session.sessionId) { mutableStateOf("") }
    val enabled = !vm.state.busy && session.canSendDirect
    fun submit(now: Boolean) {
        val draft = text
        vm.sendAgentMessage(draft, now) {
            if (text == draft) text = ""
            if (now || !session.isActive) list.requestScrollToItem(0)
        }
    }
    Row(Modifier.fillMaxWidth().padding(vertical = 8.dp), verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        OutlinedTextField(text, { text = it }, Modifier.weight(1f), shape = RoundedCornerShape(20.dp),
            maxLines = 5, placeholder = { Text(stringResource(R.string.agent_message)) })
        if (session.isActive && session.canInterrupt) {
            IconButton(vm::interruptAgentSession, enabled = enabled) {
                Icon(Glyph.Stop.image, stringResource(R.string.agent_interrupt), tint = MaterialTheme.colorScheme.error)
            }
        }
        if (!session.isActive || text.isNotBlank()) Column(horizontalAlignment = Alignment.CenterHorizontally) {
            Button({ submit(false) }, enabled = enabled && text.isNotBlank(),
                contentPadding = PaddingValues(horizontal = 14.dp, vertical = 8.dp)) {
                Text(stringResource(if (session.isActive) R.string.agent_queue else R.string.agent_send))
            }
            if (session.isActive && session.canSendNow) TextButton({ submit(true) }, enabled = enabled) {
                Text(stringResource(R.string.agent_send_now))
            }
        }
    }
}
