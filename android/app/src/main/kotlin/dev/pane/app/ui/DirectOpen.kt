package dev.pane.app.ui

import android.content.*
import android.os.Build
import android.widget.Toast
import androidx.annotation.StringRes
import androidx.compose.foundation.layout.*
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.content.FileProvider
import dev.pane.app.R
import dev.pane.app.api.Entry
import dev.pane.app.api.PaneLanApi
import kotlinx.coroutines.*
import java.io.File
import java.util.UUID

internal fun copyText(context: Context, label: String, text: String): Boolean {
    return try {
        checkNotNull(context.getSystemService(ClipboardManager::class.java))
            .setPrimaryClip(ClipData.newPlainText(label, text))
        if (Build.VERSION.SDK_INT < 33) Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
        true
    } catch (_: Exception) {
        // The Binder transaction limit can be smaller than a text preview.
        Toast.makeText(context, R.string.copy_failed, Toast.LENGTH_LONG).show()
        false
    }
}

internal class TemporaryOpens(private val context: Context) {
    private val root get() = File(context.cacheDir, "temp_open")
    private val authority get() = context.packageName + ".fileprovider"
    var handedOff = false
        private set

    fun clear(): Job {
        handedOff = false
        return cleanup.launch {
            root.listFiles()?.forEach { file ->
                runCatching {
                    context.revokeUriPermission(FileProvider.getUriForFile(context, authority, file),
                        Intent.FLAG_GRANT_READ_URI_PERMISSION)
                }
                file.delete()
            }
        }
    }

    suspend fun stage(vm: LanViewModel, item: Selection): File? {
        val extension = item.entry.extension
        require(extension in types)
        val generation = vm.previewGeneration
        return withContext(files) {
            val file = File(root, "${UUID.randomUUID()}.$extension")
            var complete = false
            try {
                check(root.isDirectory || root.mkdirs())
                // Create once on the same serial IO dispatcher as cleanup. A late writer cannot
                // recreate an unlinked file, and an old sweep cannot remove the new generation.
                file.outputStream().use { output ->
                    if (!withContext(Dispatchers.Main.immediate) {
                        generation == vm.previewGeneration && vm.stream(item) { output.write(it) }
                    }) return@withContext null
                }
                complete = file.length() == item.entry.version.size && generation == vm.previewGeneration
                file.takeIf { complete }
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                null
            } finally {
                if (!complete) file.delete()
            }
        }
    }

    suspend fun stagePhoto(api: PaneLanApi, entry: Entry, renew: suspend () -> Entry): File {
        require(entry.isImage)
        return withContext(files) {
            check(root.isDirectory || root.mkdirs())
            val file = File.createTempFile("photo-", ".${entry.extension}", root)
            var complete = false
            try {
                api.downloadFile(entry, { java.nio.file.Files.newOutputStream(file.toPath(),
                    java.nio.file.StandardOpenOption.WRITE) }, file::inputStream, renew)
                ensureActive()
                complete = true
                file
            } finally {
                if (!complete) file.delete()
            }
        }
    }

    fun share(activity: Context, file: File) {
        try {
            val uri = FileProvider.getUriForFile(context, authority, file)
            val send = Intent(Intent.ACTION_SEND).apply {
                type = photoMimeType(file.extension)
                putExtra(Intent.EXTRA_STREAM, uri)
                clipData = ClipData.newRawUri(null, uri)
                addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            }
            activity.startActivity(Intent.createChooser(send, null))
            handedOff = true
        } catch (_: RuntimeException) {
            cleanup.launch { file.delete() }
            Toast.makeText(activity, R.string.no_viewer, Toast.LENGTH_LONG).show()
        }
    }

    fun handoff(activity: Context, file: File) {
        try {
            val uri = FileProvider.getUriForFile(context, authority, file)
            val intent = Intent(Intent.ACTION_VIEW).setDataAndType(uri, types.getValue(file.extension))
                .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            activity.startActivity(intent)
            handedOff = true
        } catch (_: RuntimeException) {
            cleanup.launch { file.delete() }
            Toast.makeText(activity, R.string.no_viewer, Toast.LENGTH_LONG).show()
        }
    }

    companion object {
        // Process lifetime so startup and ViewModel teardown share the same ordering.
        @OptIn(ExperimentalCoroutinesApi::class)
        private val files = Dispatchers.IO.limitedParallelism(1)
        private val cleanup = CoroutineScope(SupervisorJob() + files)
        private val types = mapOf(
            "pdf" to "application/pdf", "doc" to "application/msword", "xls" to "application/vnd.ms-excel",
            "ppt" to "application/vnd.ms-powerpoint",
            "docx" to "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
            "xlsx" to "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
            "pptx" to "application/vnd.openxmlformats-officedocument.presentationml.presentation"
        )
    }
}

@Composable internal fun DirectOpen(vm: LanViewModel, item: Selection) {
    Column(Modifier.fillMaxSize().safeDrawingPadding()) {
        Row(Modifier.fillMaxWidth().padding(end = 16.dp), verticalAlignment = Alignment.CenterVertically) {
            GlyphButton(Glyph.Back, R.string.back, click = vm::back)
            Text(item.entry.name, Modifier.weight(1f), maxLines = 2, overflow = TextOverflow.Ellipsis,
                style = MaterialTheme.typography.titleMedium)
        }
        HorizontalDivider()
        vm.state.message?.let {
            Text(it.resolve(androidx.compose.ui.platform.LocalContext.current), Modifier.padding(16.dp))
        }
        when (vm.state.screen) {
            Screen.TEXT_VIEWER -> TextViewer(vm, item)
            Screen.PDF_VIEWER -> PdfViewer(vm, item)
            Screen.DOC_VIEWER -> OfficeViewer(vm, item)
            Screen.INSTALL -> ApkInstaller(vm, item)
            else -> Unit
        }
    }
}

@Composable internal fun ReaderStatus(error: Boolean, @StringRes message: Int = R.string.read_failed) {
    Box(Modifier.fillMaxSize().padding(24.dp), contentAlignment = Alignment.Center) {
        if (error) Text(stringResource(message)) else CircularProgressIndicator()
    }
}
