@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.text.format.Formatter
import androidx.annotation.StringRes
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import java.text.DateFormat
import java.util.Date

@Composable internal fun TransferBanner(transfer: Transfer, cancel: () -> Unit) {
    val context = LocalContext.current
    val size = transfer.size
    val done = Formatter.formatShortFileSize(context, transfer.done)
    val fraction = if (size <= 0) 0f else (transfer.done.toDouble() / size).toFloat().coerceIn(0f, 1f)
    val detail = when {
        size < 0 -> stringResource(R.string.hashing, done)
        transfer.done == size -> stringResource(if (transfer.upload) R.string.committing else R.string.verifying, done)
        else -> stringResource(R.string.transfer_progress, (fraction * 100).toInt(), done, Formatter.formatShortFileSize(context, size))
    }
    Surface(shape = MaterialTheme.shapes.medium, color = MaterialTheme.colorScheme.secondaryContainer) {
        Row(Modifier.fillMaxWidth().padding(start = 14.dp, end = 6.dp, top = 8.dp, bottom = 8.dp),
            verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                val name = transfer.name.ifBlank { stringResource(R.string.upload_file) }
                Text(if (transfer.count == 1) name else stringResource(R.string.batch_progress, transfer.index, transfer.count, name),
                    maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleSmall)
                Text(detail, style = MaterialTheme.typography.labelMedium)
                Spacer(Modifier.height(4.dp))
                if (size < 0 || transfer.done == size) LinearProgressIndicator(Modifier.fillMaxWidth())
                else LinearProgressIndicator(progress = { fraction }, modifier = Modifier.fillMaxWidth())
            }
            TextButton(cancel) { Text(stringResource(R.string.cancel)) }
        }
    }
}

@Composable internal fun FileSearch(vm: LanViewModel) {
    val focus = LocalFocusManager.current
    val requester = remember { FocusRequester() }
    var query by remember(vm.state.query, vm.state.path) { mutableStateOf(vm.state.query.orEmpty()) }
    val submit = { focus.clearFocus(); vm.search(query) }
    OutlinedTextField(query, { query = it.take(255) }, Modifier.fillMaxWidth().padding(bottom = 8.dp).focusRequester(requester),
        singleLine = true, enabled = !vm.state.busy, label = { Text(stringResource(R.string.search_folder)) },
        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Search),
        keyboardActions = KeyboardActions(onSearch = { submit() }),
        trailingIcon = { GlyphButton(Glyph.Search, R.string.file_search,
            enabled = query.isNotBlank() && !vm.state.busy, click = submit) })
    if (vm.state.searchOpen && !vm.state.busy) LaunchedEffect(vm.state.directory) {
        // Let the action sheet release its window and the new text field finish layout.
        withFrameNanos { }
        requester.requestFocus()
    }
}

@Composable internal fun AddMenu(vm: LanViewModel, pickDocument: (Boolean) -> Unit) {
    val share = vm.state.share ?: return
    var menu by remember { mutableStateOf(false) }
    var create by remember { mutableStateOf(false) }
    Box {
        GlyphButton(Glyph.Add, R.string.add_item, enabled = !vm.state.busy) { menu = true }
        DropdownMenu(menu, { menu = false }) {
            if (share.organize) DropdownMenuItem(text = { Text(stringResource(R.string.new_folder)) },
                onClick = { menu = false; create = true })
            if (share.upload) {
                DropdownMenuItem(text = { Text(stringResource(R.string.upload_file)) },
                    onClick = { menu = false; pickDocument(false) })
                DropdownMenuItem(text = { Text(stringResource(R.string.upload_files)) },
                    onClick = { menu = false; pickDocument(true) })
            }
        }
    }
    if (create) NameDialog("", { create = false }) { vm.organize(Organize.MKDIR, it) }
}

@Composable private fun NameDialog(original: String, close: () -> Unit, confirm: (String) -> Unit) {
    var value by remember { mutableStateOf(original) }
    val valid = validName(value)
    AlertDialog(onDismissRequest = close,
        title = { Text(stringResource(if (original.isEmpty()) R.string.new_folder else R.string.rename)) },
        text = {
            OutlinedTextField(value, { value = it }, singleLine = true,
                label = { Text(stringResource(R.string.item_name)) }, isError = value.isNotEmpty() && !valid,
                supportingText = { if (value.isNotEmpty() && !valid) Text(stringResource(R.string.invalid_name)) })
        },
        confirmButton = {
            TextButton({ confirm(value); close() }, enabled = valid && value != original) {
                Text(stringResource(if (original.isEmpty()) R.string.create else R.string.rename))
            }
        },
        dismissButton = { TextButton(close) { Text(stringResource(R.string.cancel)) } })
}

@Composable internal fun FileActions(vm: LanViewModel, gate: AuthGate, item: Selection) {
    val share = vm.state.share ?: return
    val entry = item.entry
    val fullPath = item.path.shareId + "/" + item.path.relativePath
    val context = LocalContext.current
    val favorite = vm.state.favorites.any { it.shareId == item.path.shareId && it.relativePath == item.path.relativePath }
    var rename by remember(item) { mutableStateOf(false) }
    var details by remember(item) { mutableStateOf(false) }
    val picker = vm.state.destination
    if (picker != null) return FolderPicker(vm, picker, listOf(item))
    if (rename) return NameDialog(entry.name, vm::dismissSelection) { vm.organize(Organize.RENAME, it) }
    if (details) return ItemDetails(entry, fullPath, share, vm::dismissSelection)
    fun copy(@StringRes label: Int, value: String) {
        if (copyText(context, context.getString(label), value)) vm.dismissSelection()
    }
    ModalBottomSheet(onDismissRequest = vm::dismissSelection,
        sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)) {
        Column(Modifier.verticalScroll(rememberScrollState()).padding(horizontal = 12.dp).padding(bottom = 12.dp)) {
            Text(entry.name, Modifier.padding(horizontal = 12.dp), style = MaterialTheme.typography.titleMedium,
                maxLines = 2, overflow = TextOverflow.Ellipsis)
            Text(fullPath, Modifier.padding(12.dp), style = MaterialTheme.typography.bodySmall,
                maxLines = 2, overflow = TextOverflow.Ellipsis)
            HorizontalDivider()
            if (entry.directory) Action(Glyph.Folder, R.string.open_folder) { vm.openSelectedFolder() }
            Action(Glyph.Star, if (favorite) R.string.unfavorite else R.string.favorite) { vm.toggleFavorite(item) }
            if (entry.directory && share.search)
                Action(Glyph.Search, R.string.search_in_folder) { vm.openSelectedFolder(search = true) }
            if (!entry.directory && share.download)
                Action(Glyph.Download, R.string.download_file) { vm.download(item) }
            if (share.organize) {
                HorizontalDivider()
                Action(Glyph.Rename, R.string.rename) { rename = true }
                Action(Glyph.Move, R.string.move_to) { vm.pickDestination(Organize.MOVE) }
                if (!entry.directory) Action(Glyph.Copy, R.string.copy_to) { vm.pickDestination(Organize.COPY) }
            }
            HorizontalDivider()
            Action(Glyph.Copy, R.string.copy_name) { copy(R.string.item_name, entry.name) }
            Action(Glyph.Copy, R.string.copy_path) { copy(R.string.full_path, fullPath) }
            Action(Glyph.Info, R.string.item_details) { details = true }
            if (share.recycle) {
                HorizontalDivider()
                Action(Glyph.Trash, R.string.move_trash) { vm.tagTrash(item, gate) }
                Text(stringResource(R.string.trash_notice), Modifier.padding(horizontal = 12.dp),
                    style = MaterialTheme.typography.bodySmall)
            }
        }
    }
}

@Composable private fun ItemDetails(entry: Entry, fullPath: String, share: Share, close: () -> Unit) {
    val locale = LocalConfiguration.current.locales[0]
    val modified = remember(entry.version, locale) {
        DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.MEDIUM, locale)
            .format(Date(entry.version.mtimeUnixNano / 1_000_000))
    }
    AlertDialog(onDismissRequest = close, title = { Text(stringResource(R.string.item_details)) },
        text = {
            SelectionContainer {
                Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    Detail(R.string.item_name, entry.name)
                    Detail(R.string.full_path, fullPath)
                    val type = when {
                        entry.directory -> stringResource(R.string.folder)
                        entry.extension.isBlank() -> stringResource(R.string.file)
                        else -> stringResource(R.string.file) + " · ." + entry.extension
                    }
                    Detail(R.string.sort_type, type)
                    Detail(R.string.sort_modified, modified)
                    if (!entry.directory)
                        Detail(R.string.sort_size, Formatter.formatFileSize(LocalContext.current, entry.version.size))
                    Detail(R.string.share_permissions, permissionSummary(share))
                }
            }
        },
        confirmButton = { TextButton(close) { Text(stringResource(R.string.close)) } })
}

@Composable private fun Detail(@StringRes label: Int, value: String) {
    Column {
        Text(stringResource(label), style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.primary)
        Text(value, style = MaterialTheme.typography.bodyMedium)
    }
}

@Composable private fun Action(icon: Glyph, @StringRes label: Int, click: () -> Unit) {
    DropdownMenuItem(text = { Text(stringResource(label)) }, onClick = click, leadingIcon = { Icon(icon.image, null) })
}

@Composable internal fun BatchActions(vm: LanViewModel, gate: AuthGate, selected: FileSelection) {
    val share = vm.state.share ?: return
    val enabled = !vm.state.busy && selected.items.isNotEmpty()
    var reviewing by remember(selected) { mutableStateOf(false) }
    if (share.download) GlyphButton(Glyph.Download, R.string.download_file, enabled = enabled && selected.files.isNotEmpty()) {
        vm.downloadSelected()
    }
    if (share.organize) GlyphButton(Glyph.Move, R.string.move_to, enabled = enabled, click = vm::pickBatchDestination)
    if (share.organize && share.recycle) {
        GlyphButton(Glyph.Trash, R.string.move_trash, enabled = enabled) { reviewing = true }
        if (reviewing) AlertDialog(
            onDismissRequest = { reviewing = false },
            title = { Text(stringResource(R.string.move_trash)) },
            text = {
                LazyColumn(Modifier.heightIn(max = 400.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    item { Text(stringResource(R.string.trash_notice)) }
                    items(selected.items) { item ->
                        Text(item.path.shareId + "/" + item.path.relativePath, style = MaterialTheme.typography.bodyMedium)
                    }
                }
            },
            confirmButton = {
                TextButton({
                    reviewing = false
                    vm.trashSelected(selected, gate)
                }, enabled = enabled) { Text(stringResource(R.string.move_trash)) }
            },
            dismissButton = { TextButton({ reviewing = false }) { Text(stringResource(R.string.cancel)) } }
        )
    }
    vm.state.destination?.let { FolderPicker(vm, it, selected.items) }
}

@Composable private fun FolderPicker(vm: LanViewModel, picker: Destination, sources: List<Selection>) {
    val folder = picker.folder
    val move = picker.operation == Organize.MOVE
    val enabled = !vm.state.busy
    val same = sources.any { it.path.parent == folder }
    val inside = sources.any { it.containsDestination(folder) }
    AlertDialog(onDismissRequest = vm::dismissSelection,
        title = { Text(stringResource(if (move) R.string.move_to else R.string.copy_to)) },
        text = {
            Column {
                if (folder != null) Row(verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.back, enabled = enabled) {
                        vm.browseDestination(if (folder.relativePath.isEmpty()) null else folder.parent)
                    }
                    Text(folder.shareId + "/" + folder.relativePath, maxLines = 2, overflow = TextOverflow.Ellipsis)
                }
                if (!enabled) LinearProgressIndicator(Modifier.fillMaxWidth())
                vm.state.message?.let { Text(it.resolve(LocalContext.current), color = MaterialTheme.colorScheme.error) }
                if (same) Text(stringResource(R.string.same_destination), style = MaterialTheme.typography.bodySmall)
                if (inside) Text(stringResource(R.string.invalid_folder_move), style = MaterialTheme.typography.bodySmall)
                key(folder) {
                    LazyColumn(Modifier.heightIn(max = 320.dp)) {
                        if (folder == null) items(vm.state.shares.filter { it.browse && it.organize }) { share ->
                            DestinationRow(share.id, enabled) { vm.browseDestination(SharePath(share.id)) }
                        } else {
                            items(picker.children) { child ->
                                val target = folder.child(child.name)
                                val blocked = sources.any { it.containsDestination(target) }
                                DestinationRow(child.name, enabled && !blocked) { vm.browseDestination(target) }
                                if (blocked) Text(stringResource(R.string.invalid_folder_move),
                                    Modifier.padding(horizontal = 12.dp), style = MaterialTheme.typography.bodySmall)
                            }
                            if (picker.cursor != null) item {
                                TextButton({ vm.browseDestination(folder, more = true) }, enabled = enabled) {
                                    Text(stringResource(R.string.load_more))
                                }
                            } else if (picker.children.isEmpty()) item {
                                Text(stringResource(R.string.no_subfolders), Modifier.padding(12.dp))
                            }
                        }
                    }
                }
            }
        },
        confirmButton = {
            TextButton({
                if (vm.state.multi != null) vm.moveSelected() else vm.organize(picker.operation, sources.single().entry.name)
            }, enabled = enabled && folder != null && !same && !inside) {
                Text(stringResource(if (move) R.string.move_here else R.string.copy_here))
            }
        },
        dismissButton = { TextButton(vm::dismissSelection, enabled = enabled) { Text(stringResource(R.string.cancel)) } })
}

@Composable private fun DestinationRow(name: String, enabled: Boolean, click: () -> Unit) {
    DropdownMenuItem(text = { Text(name) }, onClick = click, enabled = enabled,
        leadingIcon = { Icon(Glyph.Folder.image, null) }, trailingIcon = { Icon(Glyph.Next.image, null) })
}
