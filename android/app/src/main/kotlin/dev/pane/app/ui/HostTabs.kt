@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.text.format.Formatter
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.Share
import java.text.DateFormat
import java.util.Date

@Composable internal fun permissionSummary(share: Share): String = listOfNotNull(
    stringResource(when {
        !share.browse -> R.string.browse_denied
        !share.search && !share.stat && !share.preview && !share.upload && !share.download &&
            !share.organize && !share.recycle -> R.string.browse_only
        else -> R.string.can_browse
    }),
    if (share.search) stringResource(R.string.file_search) else null,
    if (share.stat) stringResource(R.string.can_stat) else null,
    if (share.preview) stringResource(R.string.can_preview) else null,
    if (share.upload) stringResource(R.string.can_upload) else null,
    if (share.download) stringResource(R.string.can_download) else null,
    if (share.organize) stringResource(R.string.can_organize) else null,
    if (share.recycle) stringResource(R.string.trash) else null
).joinToString(" · ")

@Composable internal fun HostTabs(vm: LanViewModel) {
    SingleChoiceSegmentedButtonRow(Modifier.fillMaxWidth()) {
        HostTab.entries.forEachIndexed { index, tab ->
            SegmentedButton(vm.state.tab == tab, { vm.selectTab(tab) },
                shape = SegmentedButtonDefaults.itemShape(index, HostTab.entries.size),
                enabled = !vm.state.busy, icon = {}) {
                Text(stringResource(tab.label), maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
        }
    }
}

@Composable internal fun SavedItems(vm: LanViewModel) {
    val state = vm.state
    val favorites = state.tab == HostTab.FAVORITES
    val empty = if (favorites) state.favorites.isEmpty() else state.trash.isEmpty()
    if (!favorites) Text(stringResource(R.string.trash_notice), Modifier.padding(vertical = 12.dp),
        style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
    PullToRefreshBox(state.busy, vm::refreshVisible, Modifier.fillMaxSize()) {
        if (empty && !state.busy && state.message == null)
            Text(stringResource(if (favorites) R.string.no_favorites else R.string.trash_empty),
                Modifier.align(Alignment.Center).padding(16.dp))
        LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(vertical = 8.dp),
            verticalArrangement = Arrangement.spacedBy(6.dp)) {
            if (favorites) items(state.favorites) { item ->
                Surface({ vm.openFavorite(item) }, Modifier.fillMaxWidth(), enabled = !state.busy,
                    shape = MaterialTheme.shapes.large) {
                    Row(Modifier.padding(12.dp), verticalAlignment = Alignment.CenterVertically) {
                        SavedLabel(item.displayName, item.shareId + "/" + item.relativePath)
                        GlyphButton(Glyph.Star, R.string.unfavorite, enabled = !state.busy) { vm.unfavorite(item) }
                    }
                }
            } else items(state.trash) { item ->
                val date = DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT,
                    LocalConfiguration.current.locales[0]).format(Date.from(item.taggedAt))
                val size = Formatter.formatShortFileSize(LocalContext.current, item.version.size)
                Surface(shape = MaterialTheme.shapes.large) {
                    Row(Modifier.fillMaxWidth().padding(12.dp), verticalAlignment = Alignment.CenterVertically) {
                        SavedLabel(item.name, item.path.shareId + "/" + item.path.relativePath + "\n" +
                            stringResource(R.string.trash_details, size, date))
                        if (state.canRestore(item)) TextButton({ vm.restoreTrash(item) }, enabled = !state.busy) {
                            Text(stringResource(R.string.restore))
                        }
                    }
                }
            }
        }
    }
}

@Composable private fun RowScope.SavedLabel(name: String, detail: String) {
    Column(Modifier.weight(1f)) {
        Text(name, maxLines = 2, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleSmall)
        Text(detail, Modifier.padding(top = 4.dp), style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}
