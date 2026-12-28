@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.content.res.Configuration
import android.text.format.Formatter
import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.grid.GridCells
import androidx.compose.foundation.lazy.grid.GridItemSpan
import androidx.compose.foundation.lazy.grid.LazyGridState
import androidx.compose.foundation.lazy.grid.LazyVerticalGrid
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import java.text.DateFormat
import java.util.Date
import kotlin.math.abs
import kotlin.math.roundToInt

@get:androidx.annotation.StringRes
private val SortBy.labelRes get() = when (this) {
    SortBy.NAME -> R.string.sort_name
    SortBy.MODIFIED -> R.string.sort_modified
    SortBy.SIZE -> R.string.sort_size
    SortBy.TYPE -> R.string.sort_type
}

@Composable internal fun Browser(vm: LanViewModel, gate: AuthGate, pickDocument: (Boolean) -> Unit) {
    val state = vm.state
    if (!state.available) {
        Text(stringResource(R.string.browser_paused), Modifier.padding(vertical = 20.dp))
        Button(vm::back) { Text(stringResource(R.string.your_computers)) }
        return
    }
    val grid = state.viewMode == ViewMode.GRID
    val count = if (state.share == null) state.shares.size else state.entries.size
    if (state.share == null) {
        HostTabs(vm)
        if (state.tab == HostTab.AGENTS) {
            AgentCenter(vm, gate)
            return
        }
        if (state.tab != HostTab.SHARES) {
            SavedItems(vm)
            return
        }
    }
    state.transfer?.let { TransferBanner(it, vm::cancelTransfer) }
    var search by remember(state.share, state.path, state.query) { mutableStateOf(state.query != null) }
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        if (state.share != null && state.query == null) SortMenu(state, vm)
        Text(pluralStringResource(if (state.nextCursor != null) R.plurals.loaded_items else R.plurals.item_count, count, count),
            modifier = Modifier.padding(start = 8.dp).weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis,
            style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
        if (state.share?.search == true) GlyphButton(if (search) Glyph.Close else Glyph.Search,
            if (search) R.string.close_search else R.string.file_search, enabled = !state.busy) {
            search = !search
            if (!search && state.query != null) vm.back()
        }
        if (state.query == null && state.share?.let { it.upload || it.organize } == true)
            AddMenu(vm, pickDocument)
        GlyphButton(if (grid) Glyph.List else Glyph.Grid, if (grid) R.string.list_view else R.string.grid_view,
            enabled = !state.busy, click = vm::toggleView)
    }
    if (search) FileSearch(vm)
    state.selection?.let { FileActions(vm, gate, it) }
    PullToRefreshBox(isRefreshing = state.busy && state.transfer == null, onRefresh = vm::refreshVisible, modifier = Modifier.fillMaxSize()) {
        if (state.empty) Text(stringResource(when {
            state.query != null -> R.string.no_matches
            state.share == null -> R.string.no_shares
            else -> R.string.empty_folder
        }),
            Modifier.align(Alignment.Center).padding(16.dp))
        key(state.scroll, state.viewMode) {
            val mode = state.viewMode
            val initial = remember { state.scroll[mode] }
            val spacing = Arrangement.spacedBy(10.dp)
            val padding = PaddingValues(top = 6.dp, bottom = 20.dp)
            if (grid) {
                val config = LocalConfiguration.current
                val cols = if (config.orientation == Configuration.ORIENTATION_LANDSCAPE ||
                    config.smallestScreenWidthDp >= 600) 3 else 2
                val layout = remember { LazyGridState(initial.firstVisibleItemIndex, initial.firstVisibleItemScrollOffset) }
                val visible by remember { derivedStateOf { layout.layoutInfo.visibleItemsInfo.map { it.index }.toSet() } }
                RememberScroll(state.scroll, mode) {
                    ScrollPosition(layout.firstVisibleItemIndex, layout.firstVisibleItemScrollOffset)
                }
                LazyVerticalGrid(GridCells.Fixed(cols), Modifier.fillMaxSize(), state = layout, contentPadding = padding,
                    horizontalArrangement = spacing, verticalArrangement = spacing) {
                    items(count) { Tile(vm, state, it, true, it in visible) }
                    if (state.nextCursor != null) item(span = { GridItemSpan(maxLineSpan) }) { More(vm, state) }
                }
                FastScrollbar(count, { layout.firstVisibleItemIndex }) { layout.requestScrollToItem(it) }
            } else {
                val layout = remember { LazyListState(initial.firstVisibleItemIndex, initial.firstVisibleItemScrollOffset) }
                val visible by remember { derivedStateOf { layout.layoutInfo.visibleItemsInfo.map { it.index }.toSet() } }
                RememberScroll(state.scroll, mode) {
                    ScrollPosition(layout.firstVisibleItemIndex, layout.firstVisibleItemScrollOffset)
                }
                LazyColumn(Modifier.fillMaxSize(), state = layout, contentPadding = padding,
                    verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    items(count) { Tile(vm, state, it, false, it in visible) }
                    if (state.nextCursor != null) item { More(vm, state) }
                }
                FastScrollbar(count, { layout.firstVisibleItemIndex }) { layout.requestScrollToItem(it) }
            }
        }
    }
}

@Composable private fun RememberScroll(memory: ScrollMemory, mode: ViewMode, read: () -> ScrollPosition) {
    LaunchedEffect(memory, mode) { snapshotFlow(read).collect { memory[mode] = it } }
    DisposableEffect(memory, mode) { onDispose { memory[mode] = read() } }
}

@Composable internal fun Breadcrumbs(state: LanState, vm: LanViewModel) {
    val scroll = rememberScrollState()
    val share = checkNotNull(state.share)
    val parts = listOf(share.id) + state.path.split('/').filter { it.isNotEmpty() }
    LaunchedEffect(state.path, scroll.maxValue) {
        if (scroll.maxValue != Int.MAX_VALUE) scroll.animateScrollTo(scroll.maxValue)
    }
    Row(Modifier.horizontalScroll(scroll), verticalAlignment = Alignment.CenterVertically) {
        parts.forEachIndexed { i, name ->
            if (i > 0) Icon(Glyph.Next.image, null, Modifier.size(14.dp), tint = Color(0xff74938b))
            val path = parts.subList(1, i + 1).joinToString("/")
            TextButton({ vm.open(share, path) }, enabled = !state.busy, contentPadding = PaddingValues(6.dp)) {
                Text(name, maxLines = 1, color = if (i == parts.lastIndex) MaterialTheme.colorScheme.onSurface
                    else MaterialTheme.colorScheme.primary)
            }
        }
    }
}

@Composable private fun SortMenu(state: LanState, vm: LanViewModel) {
    var expanded by remember { mutableStateOf(false) }
    val asc = state.sortOrder == SortOrder.ASC
    Box {
        AssistChip({ expanded = true }, { Text(stringResource(state.sortBy.labelRes)) },
            enabled = !state.busy, leadingIcon = {
                Icon((if (asc) Glyph.Up else Glyph.Down).image, stringResource(if (asc) R.string.ascending else R.string.descending),
                    Modifier.size(16.dp))
            })
        DropdownMenu(expanded, { expanded = false }) {
            SortBy.entries.forEach { option ->
                DropdownMenuItem(text = { Text(stringResource(option.labelRes)) },
                    trailingIcon = { if (state.sortBy == option) Icon(Glyph.Check.image, null) },
                    onClick = { expanded = false; vm.sort(option, state.sortOrder) })
            }
            HorizontalDivider()
            SortOrder.entries.forEach { order ->
                DropdownMenuItem(text = { Text(stringResource(if (order == SortOrder.ASC) R.string.ascending else R.string.descending)) },
                    trailingIcon = { if (order == state.sortOrder) Icon(Glyph.Check.image, null) },
                    onClick = { expanded = false; vm.sort(state.sortBy, order) })
            }
        }
    }
}

@Composable private fun More(vm: LanViewModel, state: LanState) {
    OutlinedButton(vm::more,
        modifier = Modifier.fillMaxWidth(), enabled = !state.busy) { Text(stringResource(R.string.load_more)) }
}

@Composable private fun Tile(vm: LanViewModel, state: LanState, index: Int, grid: Boolean, visible: Boolean) {
    val entry = state.entries.getOrNull(index)
    val share = if (entry == null) state.shares[index] else null
    val title = entry?.name ?: checkNotNull(share).id
    val detail = when {
        share != null -> permissionSummary(share)
        entry == null || entry.directory -> stringResource(R.string.folder)
        grid -> ""
        else -> {
            val locale = LocalConfiguration.current.locales[0]
            val date = remember(entry.version, locale) {
                DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT, locale)
                    .format(Date(entry.version.mtimeUnixNano / 1_000_000))
            }
            val type = entry.extension.uppercase().take(12).ifBlank { stringResource(R.string.file) }
            val size = Formatter.formatShortFileSize(LocalContext.current, entry.version.size)
            "$date  ·  $size  ·  $type"
        }
    }
    val preview = visible && state.share?.preview == true && entry != null && (entry.isImage || entry.isVideo)
    Surface(onClick = { if (entry != null) vm.choose(entry) else vm.open(checkNotNull(share)) },
        modifier = Modifier.fillMaxWidth(), enabled = !state.busy, shape = RoundedCornerShape(16.dp)) {
        if (grid) {
            Column(Modifier.padding(7.dp)) {
                Artwork(vm, entry, true, preview)
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(title, Modifier.weight(1f).padding(5.dp, 7.dp, 5.dp, 4.dp), minLines = 2, maxLines = 2,
                        overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.bodyMedium)
                    if (entry != null) GlyphButton(Glyph.More, R.string.item_actions, enabled = !state.busy) { vm.actions(entry) }
                }
                if (share != null) Text(detail, Modifier.padding(horizontal = 5.dp), style = MaterialTheme.typography.labelSmall)
            }
        } else {
            Row(Modifier.padding(10.dp), verticalAlignment = Alignment.CenterVertically) {
                Artwork(vm, entry, false, preview)
                Column(Modifier.padding(start = 12.dp).weight(1f)) {
                    Text(title, maxLines = 2, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleSmall)
                    Text(detail, Modifier.padding(top = 4.dp), style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
                if (entry == null) Icon(Glyph.Next.image, null, Modifier.size(18.dp))
                else GlyphButton(Glyph.More, R.string.item_actions, enabled = !state.busy) { vm.actions(entry) }
            }
        }
    }
}

@Composable private fun Artwork(vm: LanViewModel, entry: Entry?, grid: Boolean, load: Boolean) {
    val (glyph, tint) = when {
        entry == null || entry.directory -> Glyph.Folder to Color(0xffba7410)
        entry.isVideo -> Glyph.Video to Color(0xff6553bb)
        entry.isImage -> Glyph.Picture to Color(0xff007f72)
        else -> Glyph.File to Color(0xff4679a6)
    }
    val size = if (grid) Modifier.fillMaxWidth().aspectRatio(1.6f) else Modifier.size(56.dp)
    Box(size.clip(RoundedCornerShape(11.dp)).background(tint.copy(alpha = .11f)), contentAlignment = Alignment.Center) {
        val preview = if (load && entry != null) key(entry.fileId, entry.version) {
            produceState<Preview?>(null) { value = vm.thumbnail(entry) }.value
        } else null
        if (preview != null) Image(preview.bitmap, null, Modifier.matchParentSize(), contentScale = ContentScale.Crop)
        else Icon(glyph.image, null, Modifier.size(if (grid) 40.dp else 26.dp), tint)
        if (entry?.isVideo == true && (grid || preview?.durationMs != null)) {
            Row(Modifier.align(Alignment.BottomEnd).padding(if (grid) 5.dp else 2.dp)
                .background(Color.Black.copy(alpha = .72f), RoundedCornerShape(6.dp))
                .padding(horizontal = 4.dp, vertical = 1.dp), verticalAlignment = Alignment.CenterVertically) {
                if (grid) Icon(Glyph.Play.image, null, Modifier.size(12.dp), Color.White)
                preview?.durationMs?.let {
                    Text(stamp(it), fontSize = if (grid) 11.sp else 9.sp, lineHeight = 13.sp, maxLines = 1, color = Color.White)
                }
            }
        }
    }
}

@Composable private fun BoxScope.FastScrollbar(count: Int, first: () -> Int, jump: (Int) -> Unit) {
    if (count < 24) return
    var target by remember(count) { mutableStateOf<Int?>(null) }
    val current by remember(count) { derivedStateOf { first() } }
    val fraction = (target ?: current).toFloat() / (count - 1)
    BoxWithConstraints(Modifier.align(Alignment.CenterEnd).fillMaxHeight()) {
        val travel = (maxHeight - 42.dp).coerceAtLeast(0.dp)
        Box(Modifier.align(Alignment.CenterEnd).fillMaxHeight().width(22.dp).pointerInput(count) {
            awaitEachGesture {
                val down = awaitFirstDown()
                val radius = 21.dp.toPx()
                val height = (size.height - 2 * radius).coerceAtLeast(1f)
                val center = radius + height * first() / (count - 1)
                if (abs(down.position.y - center) > radius + 10.dp.toPx()) return@awaitEachGesture
                down.consume()
                try {
                    while (true) {
                        val change = awaitPointerEvent().changes.firstOrNull { it.id == down.id } ?: break
                        change.consume()
                        if (!change.pressed) break
                        val value = ((change.position.y - radius) / height).coerceIn(0f, 1f)
                        val index = (value * (count - 1)).roundToInt()
                        if (index != target) { target = index; jump(index) }
                    }
                } finally { target = null }
            }
        }) {
            Box(Modifier.align(Alignment.TopEnd).offset(y = travel * fraction)
                .size(if (target == null) 4.dp else 8.dp, 42.dp)
                .background(MaterialTheme.colorScheme.primary.copy(alpha = if (target == null) .4f else .95f),
                    RoundedCornerShape(9.dp)))
        }
        target?.let {
            Surface(Modifier.padding(end = 28.dp).offset(y = travel * fraction), shape = MaterialTheme.shapes.medium,
                color = MaterialTheme.colorScheme.primary) {
                Text("${it + 1} / $count", Modifier.padding(10.dp), style = MaterialTheme.typography.labelMedium)
            }
        }
    }
}
