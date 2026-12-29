package dev.pane.app.ui

import android.widget.Toast
import androidx.compose.foundation.*
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import kotlinx.coroutines.*

@Composable internal fun OfficeViewer(vm: LanViewModel, item: Selection) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val extension = item.entry.extension
    val builtIn = extension == "docx" || extension == "xlsx"
    val large = item.entry.version.size > OFFICE_LIMIT
    var document by remember(item, vm.previewGeneration) { mutableStateOf<OfficeDocument?>(null) }
    var failed by remember(item, vm.previewGeneration) { mutableStateOf(false) }
    var staging by remember { mutableStateOf(false) }
    if (builtIn && !large) LaunchedEffect(item, vm.previewGeneration) {
        failed = false
        val data = vm.bytes(item, OFFICE_LIMIT)
        if (data != null) document = withContext(Dispatchers.Default) {
            try { OfficeParser.parse(data, extension == "xlsx") } catch (_: Exception) { null }
        }
        failed = document == null
    }
    fun handoff() {
        staging = true
        scope.launch {
            try {
                val file = vm.temporary.stage(vm, item)
                if (file != null) vm.temporary.handoff(context, file)
                else Toast.makeText(context, R.string.read_failed, Toast.LENGTH_LONG).show()
            } finally { staging = false }
        }
    }
    if (staging) LinearProgressIndicator(Modifier.fillMaxWidth())
    if (!builtIn || large || failed) {
        ElevatedCard(Modifier.fillMaxWidth().padding(16.dp)) {
            Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(20.dp),
                horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.spacedBy(14.dp)) {
                FileTypeIcon(item.entry.kind, Modifier.size(72.dp))
                Text(item.entry.name, style = MaterialTheme.typography.titleMedium)
                if (large || failed) Text(stringResource(if (large) R.string.office_too_large else R.string.read_failed))
                Text(stringResource(R.string.temporary_notice))
                Button(::handoff, enabled = !staging) { Text(stringResource(R.string.open_temporary)) }
            }
        }
        return
    }
    TextButton(::handoff, Modifier.fillMaxWidth(), enabled = !staging) { Text(stringResource(R.string.open_external)) }
    val doc = document ?: return ReaderStatus(false)
    if (doc.sheets.isNotEmpty()) Workbook(doc.sheets)
    else LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp)) {
        items(doc.paragraphs.size) { index ->
            val p = doc.paragraphs[index]
            Text(p.text, Modifier.fillMaxWidth().then(if (p.table) Modifier.background(Color(0xffe3eee9)).padding(8.dp)
                else Modifier), fontFamily = if (p.table) FontFamily.Monospace else FontFamily.Default,
                style = if (p.heading) MaterialTheme.typography.titleLarge else MaterialTheme.typography.bodyLarge)
        }
    }
}

@Composable private fun Workbook(sheets: List<Sheet>) {
    var selected by remember { mutableIntStateOf(0) }
    Row(Modifier.horizontalScroll(rememberScrollState()).padding(horizontal = 12.dp),
        horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        sheets.forEachIndexed { index, sheet ->
            FilterChip(index == selected, { selected = index }, { Text(sheet.name) })
        }
    }
    key(selected) {
        val rows = sheets[selected].rows
        val width = remember { rows.maxOfOrNull { it.cells.size } ?: 0 }
        LazyColumn(Modifier.fillMaxSize().horizontalScroll(rememberScrollState())) {
            items(rows.size) { i ->
                val row = rows[i]
                Row(Modifier.background(if (i % 2 == 0) Color(0xffe2eee9) else Color.White)) {
                    Text(row.number.toString(), Modifier.width(96.dp).padding(8.dp), color = MaterialTheme.colorScheme.primary)
                    repeat(width) { j ->
                        Text(row.cells.getOrNull(j).orEmpty(), Modifier.width(148.dp).padding(8.dp))
                    }
                }
            }
        }
    }
}
