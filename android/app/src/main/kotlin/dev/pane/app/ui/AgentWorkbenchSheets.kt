@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import androidx.annotation.StringRes
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.*

@Composable private fun InfoField(@StringRes label: Int, value: String) {
    if (value.isBlank()) return
    Text(stringResource(label), style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.primary)
    Text(value, Modifier.padding(bottom = 8.dp), style = MaterialTheme.typography.bodyMedium)
}

@Composable internal fun SessionInfo(session: AgentSession, dismiss: () -> Unit) {
    AlertDialog(onDismissRequest = dismiss, title = { Text(stringResource(R.string.agent_info)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                InfoField(R.string.agent_session, session.title)
                InfoField(R.string.agent_workspace, listOf(session.workspaceLabel, session.branch)
                    .filter(String::isNotBlank).joinToString(" · "))
                if (session.cwd.isNotBlank()) {
                    InfoField(R.string.full_path, session.cwd)
                    CopyAction(session.cwd, stringResource(R.string.copy_path))
                }
                InfoField(R.string.agent_provider, providerName(session.provider))
                InfoField(R.string.agent_source, stringResource(if (session.isOrca) R.string.agent_orca else R.string.agent_pane_direct))
                InfoField(R.string.agent_model, session.modelLabel)
                InfoField(R.string.agent_permission, permissionModes[session.permissionMode]?.let { stringResource(it) }
                    ?: session.permissionMode)
                InfoField(R.string.agent_created, localTime(session.createdAt))
                InfoField(R.string.agent_updated, localTime(session.updatedAt))
                InfoField(R.string.agent_id, session.sessionId)
            }
        },
        confirmButton = { TextButton(dismiss) { Text(stringResource(R.string.close)) } })
}

@Composable private fun <T> Picker(@StringRes label: Int, value: T, choices: List<T>, enabled: Boolean,
                                  select: (T) -> Unit, content: @Composable RowScope.(T) -> Unit) {
    var expanded by remember { mutableStateOf(false) }
    Box {
        OutlinedButton({ expanded = true }, Modifier.fillMaxWidth(), enabled = enabled, shape = MaterialTheme.shapes.medium,
            contentPadding = PaddingValues(horizontal = 12.dp, vertical = 10.dp)) {
            Text(stringResource(label), style = MaterialTheme.typography.labelMedium)
            Spacer(Modifier.width(12.dp))
            content(value)
            Chevron(expanded)
        }
        DropdownMenu(expanded, { expanded = false }, Modifier.heightIn(max = 340.dp)) {
            choices.forEach { choice ->
                DropdownMenuItem(text = {
                    Row(verticalAlignment = Alignment.CenterVertically) { content(choice) }
                }, onClick = { expanded = false; select(choice) },
                    trailingIcon = { if (choice == value) Icon(Glyph.Check.image, null, Modifier.size(16.dp)) })
            }
        }
    }
}

@Composable private fun OptionsRow(@StringRes label: Int? = null, content: @Composable RowScope.() -> Unit) {
    if (label != null) Text(stringResource(label), style = MaterialTheme.typography.labelLarge)
    Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(7.dp),
        content = content)
}

@Composable internal fun NewSessionSheet(vm: LanViewModel, overview: AgentsOverview, dismiss: () -> Unit) {
    val context = LocalContext.current
    var requested by remember { mutableStateOf(AgentOptions.load(context)) }
    val shares = vm.state.shares
    val choices = remember(overview, shares, requested) { AgentChoices(overview, shares, requested) }
    val selected = choices.selected
    val enabled = !vm.state.busy
    var custom by remember(choices.source) { mutableStateOf(false) }
    var cwd by remember(choices.source) { mutableStateOf("") }
    var title by remember { mutableStateOf("") }
    var prompt by remember { mutableStateOf("") }
    val validFolder = when {
        custom -> cwd.isNotBlank()
        choices.source == "orca" -> choices.workspace != null
        else -> true
    }
    ModalBottomSheet(onDismissRequest = { if (enabled) dismiss() },
        sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)) {
        Column(Modifier.fillMaxWidth().imePadding().padding(horizontal = 20.dp).padding(bottom = 12.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.agent_new), Modifier.weight(1f), style = MaterialTheme.typography.titleLarge)
                GlyphButton(Glyph.Close, R.string.cancel, enabled = enabled, click = dismiss)
            }
            Column(Modifier.weight(1f, fill = false).verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(5.dp)) {
                if (overview.orcaAvailable) OptionsRow {
                    for ((source, label) in listOf("orca" to R.string.agent_orca_local, "direct" to R.string.agent_pane_direct)) {
                        FilterChip(choices.source == source, { requested = selected.copy(source = source, workspaceId = "") },
                            { Text(stringResource(label)) }, enabled = enabled)
                    }
                }
                if (custom) {
                    OutlinedTextField(cwd, { cwd = it }, Modifier.fillMaxWidth(), enabled = enabled,
                        singleLine = true, label = { Text(stringResource(R.string.full_path)) })
                } else if (choices.workspace != null) {
                    Picker(R.string.agent_workspace, choices.workspace, choices.workspaces, enabled,
                        { requested = selected.copy(workspaceId = it.workspaceId) }) { workspace ->
                        val name = listOf(workspace.repo, workspace.name).filter(String::isNotBlank).distinct()
                            .joinToString(" / ").ifBlank { workspace.path.ifBlank { workspace.workspaceId } }
                        Text(name, Modifier.weight(1f), maxLines = 2, overflow = TextOverflow.Ellipsis)
                        if (workspace.branch.isNotBlank()) Box(Modifier.widthIn(max = 94.dp)) { BadgeLabel(workspace.branch) }
                    }
                } else Text(stringResource(if (validFolder) R.string.agent_default_folder else R.string.agent_no_folder),
                    style = MaterialTheme.typography.bodySmall)
                TextButton({ custom = !custom }, enabled = enabled) {
                    Icon(Glyph.Folder.image, null, Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(if (custom) R.string.agent_choose_folder else R.string.agent_custom_path))
                }
                if (choices.provider == null) {
                    Text(stringResource(R.string.agent_no_provider), style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                } else OptionsRow(R.string.agent_provider) {
                    choices.providers.forEach { provider ->
                        FilterChip(provider == choices.provider, {
                            requested = selected.copy(provider = provider.id, model = "", effort = "")
                        }, { Text(provider.name.ifBlank { providerName(provider.id) }) }, enabled = enabled)
                    }
                }
                choices.model?.let { model ->
                    Picker(R.string.agent_model, model, choices.models, enabled,
                        { requested = selected.copy(model = it.id, effort = "") }) {
                        Text(it.label.ifBlank { it.id }, Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis)
                    }
                    if (model.efforts.isNotEmpty()) OptionsRow(R.string.agent_effort) {
                        model.efforts.forEach { effort ->
                            FilterChip(effort == choices.effort, { requested = selected.copy(effort = effort) },
                                { Text(effort) }, enabled = enabled)
                        }
                    }
                }
                if (choices.source == "direct" && choices.provider != null && overview.supportsOptions) OptionsRow(R.string.agent_permission) {
                    permissionModes.forEach { (mode, label) ->
                        FilterChip(mode == selected.permissionMode, { requested = selected.copy(permissionMode = mode) },
                            { Text(stringResource(label)) }, enabled = enabled && (!choices.askOnly || mode == "on-request"))
                    }
                }
                OutlinedTextField(title, { title = it }, Modifier.fillMaxWidth(), enabled = enabled,
                    singleLine = true, label = { Text(stringResource(R.string.agent_title)) })
                OutlinedTextField(prompt, { prompt = it }, Modifier.fillMaxWidth(), enabled = enabled,
                    minLines = 3, maxLines = 6, label = { Text(stringResource(R.string.agent_prompt)) })
                vm.state.message?.let { Text(it.resolve(context), color = MaterialTheme.colorScheme.error) }
            }
            if (!enabled) LinearProgressIndicator(Modifier.fillMaxWidth())
            Button({
                vm.createAgentSession(selected.provider, title, if (custom) cwd else "", prompt,
                    if (custom) selected.copy(workspaceId = "") else selected)
            }, Modifier.fillMaxWidth().padding(top = 10.dp),
                enabled = enabled && choices.provider != null && validFolder && prompt.isNotBlank()) {
                Text(stringResource(R.string.agent_start))
            }
        }
    }
}
