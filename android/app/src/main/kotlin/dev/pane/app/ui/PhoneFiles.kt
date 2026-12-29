package dev.pane.app.ui

import android.content.ContentResolver
import android.content.ContentValues
import android.content.Context
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.provider.MediaStore
import android.provider.OpenableColumns
import android.webkit.MimeTypeMap
import dev.pane.app.api.Entry
import dev.pane.app.api.PaneLanApi
import dev.pane.app.api.validName
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import java.io.File
import java.io.IOException
import java.nio.file.Files

internal fun photoMimeType(extension: String) =
    MimeTypeMap.getSingleton().getMimeTypeFromExtension(extension)?.takeIf { it.startsWith("image/") }
        ?: "image/*"

internal class DocumentFailure : IOException()

// The daemon retains up to 256 completed upload sessions per connection. Keep the batch
// index continuous across connections and release every group on cancellation or failure.
internal suspend fun transferGroups(count: Int, connect: () -> PaneLanApi, send: suspend (PaneLanApi, Int) -> Unit) {
    val groupSize = 200
    for (first in 0 until count step groupSize) {
        currentCoroutineContext().ensureActive()
        connect().use { client ->
            for (index in first until minOf(first + groupSize, count)) {
                currentCoroutineContext().ensureActive()
                send(client, index)
            }
        }
    }
}

internal fun ContentResolver.documentName(uri: Uri): String {
    if (uri.scheme != ContentResolver.SCHEME_CONTENT) throw DocumentFailure()
    val name = query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use {
        if (it.moveToFirst()) it.getString(0) else null
    }
    return name?.takeIf(::validName) ?: throw DocumentFailure()
}

/** No public path or visible MediaStore row until the staged bytes have passed both SHA-256 checks. */
internal suspend fun PaneLanApi.saveDownload(context: Context, entry: Entry, renew: (suspend () -> Entry)? = null,
                                            progress: (Long, Long) -> Unit) {
    if (!validName(entry.name)) throw DocumentFailure()
    if (Build.VERSION.SDK_INT >= 29) {
        val resolver = context.contentResolver
        val collection = MediaStore.Downloads.EXTERNAL_CONTENT_URI
        val values = ContentValues().apply {
            put(MediaStore.Downloads.DISPLAY_NAME, entry.name)
            put(MediaStore.Downloads.RELATIVE_PATH, Environment.DIRECTORY_DOWNLOADS + "/Pane/")
            put(MediaStore.Downloads.MIME_TYPE, if (entry.isImage) photoMimeType(entry.extension) else MimeTypeMap.getSingleton()
                .getMimeTypeFromExtension(entry.extension) ?: "application/octet-stream")
            put(MediaStore.Downloads.IS_PENDING, 1)
        }
        val uri = resolver.insert(collection, values) ?: throw DocumentFailure()
        var published = false
        try {
            downloadFile(entry, { resolver.openOutputStream(uri) ?: throw DocumentFailure() },
                { resolver.openInputStream(uri) ?: throw DocumentFailure() }, renew, progress)
            currentCoroutineContext().ensureActive()
            val ready = ContentValues().apply { put(MediaStore.Downloads.IS_PENDING, 0) }
            if (resolver.update(uri, ready, null, null) != 1) throw DocumentFailure()
            published = true
        } finally {
            if (!published) resolver.delete(uri, null, null)
        }
    } else {
        val root = context.getExternalFilesDir(Environment.DIRECTORY_DOWNLOADS) ?: throw DocumentFailure()
        if (!root.isDirectory && !root.mkdirs()) throw DocumentFailure()
        val stage = File.createTempFile(".pane-", ".part", root)
        try {
            downloadFile(entry, stage::outputStream, stage::inputStream, renew, progress)
            var target = File(root, entry.name)
            var suffix = 1
            while (target.exists()) {
                target = File(root, "(${suffix++}) ${entry.name}")
            }
            currentCoroutineContext().ensureActive()
            Files.move(stage.toPath(), target.toPath())
        } finally {
            stage.delete()
        }
    }
}
