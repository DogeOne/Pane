package dev.pane.app.ui

import android.app.PendingIntent
import android.content.*
import android.content.pm.PackageInstaller
import android.os.Build
import android.provider.Settings
import android.text.format.Formatter
import android.widget.Toast
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.core.content.IntentCompat
import androidx.core.net.toUri
import dev.pane.app.R
import kotlinx.coroutines.*

// An explicit, non-exported target. The installer must be able to fill the status extras.
class InstallStatusReceiver : BroadcastReceiver() {
    companion object {
        private var pending by mutableStateOf<Intent?>(null)

        @Composable internal fun ConfirmWhenUnlocked() {
            val intent = pending ?: return
            val context = LocalContext.current
            LaunchedEffect(intent) {
                pending = null
                try { context.startActivity(intent) }
                catch (_: RuntimeException) { Toast.makeText(context, R.string.install_failed, Toast.LENGTH_LONG).show() }
            }
        }
    }

    override fun onReceive(context: Context, intent: Intent) {
        val id = intent.getIntExtra(PackageInstaller.EXTRA_SESSION_ID, -1)
        if (id < 0 || intent.action != "${context.packageName}.INSTALL.$id") return
        val status = intent.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE)
        if (status == PackageInstaller.STATUS_PENDING_USER_ACTION) {
            pending = IntentCompat.getParcelableExtra(intent, Intent.EXTRA_INTENT, Intent::class.java)
            if (pending != null) return
        }
        Toast.makeText(context, if (status == PackageInstaller.STATUS_SUCCESS)
            R.string.install_complete else R.string.install_failed, Toast.LENGTH_LONG).show()
    }
}

internal suspend fun streamInstall(
    context: Context, vm: LanViewModel, item: Selection, progress: (Float) -> Unit
) = installSession(context, item.entry.version.size, checkAccess = { vm.requireInstallAccess(item) }) { output ->
    val size = item.entry.version.size
    var written = 0L
    check(withContext(Dispatchers.Main.immediate) {
        vm.stream(item) { chunk ->
            output.write(chunk)
            written += chunk.size
            progress(written.toFloat() / size)
        }
    })
    check(written == size)
}

internal suspend fun installSession(
    context: Context, size: Long, packageName: String? = null, checkAccess: () -> Unit = {},
    write: suspend (java.io.OutputStream) -> Unit
) = withContext(Dispatchers.IO) {
    val manager = context.packageManager.packageInstaller
    require(size > 0)
    val params = PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL).apply {
        setSize(size)
        packageName?.let { setAppPackageName(it) }
        if (Build.VERSION.SDK_INT >= 31) setRequireUserAction(PackageInstaller.SessionParams.USER_ACTION_REQUIRED)
    }
    val id = manager.createSession(params)
    var committed = false
    var opened: PackageInstaller.Session? = null
    try {
        val session = manager.openSession(id)
        opened = session
        session.openWrite("base.apk", 0, size).use { output ->
            write(output)
            session.fsync(output)
        }
        val callback = Intent(context, InstallStatusReceiver::class.java).setAction("${context.packageName}.INSTALL.$id")
        val flags = if (Build.VERSION.SDK_INT >= 31) PendingIntent.FLAG_MUTABLE else 0
        val receiver = PendingIntent.getBroadcast(context, id, callback, flags)
        withContext(Dispatchers.Main.immediate) {
            // Serialize this final gate check and commit with Cancel, disconnect and lock.
            ensureActive()
            checkAccess()
            session.commit(receiver.intentSender)
            committed = true
        }
    } finally {
        if (!committed) runCatching { opened?.abandon() ?: manager.abandonSession(id) }
        opened?.close()
    }
}

@Composable internal fun ApkInstaller(vm: LanViewModel, item: Selection) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    var running by remember { mutableStateOf<Job?>(null) }
    var progress by remember { mutableFloatStateOf(0f) }
    var failed by remember { mutableStateOf(false) }
    val allowed = context.packageManager.canRequestPackageInstalls()
    val cancel = { running?.cancel(); vm.back() }
    AlertDialog(onDismissRequest = cancel, icon = { FileTypeIcon(FileKind.APK, Modifier.size(60.dp)) },
        title = { Text(stringResource(R.string.install_apk)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(item.entry.name, style = MaterialTheme.typography.titleMedium)
                Text(Formatter.formatFileSize(context, item.entry.version.size))
                Text(stringResource(R.string.stream_install))
                if (!allowed) Text(stringResource(R.string.allow_install))
                if (running != null) LinearProgressIndicator({ progress }, Modifier.fillMaxWidth())
                if (failed) Text(vm.state.message?.resolve(context) ?: stringResource(R.string.install_failed),
                    color = MaterialTheme.colorScheme.error)
            }
        },
        confirmButton = {
            TextButton({
                if (!context.packageManager.canRequestPackageInstalls()) {
                    try {
                        context.startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                            "package:${context.packageName}".toUri()))
                    } catch (_: RuntimeException) { failed = true }
                } else {
                    failed = false
                    progress = 0f
                    val job = scope.launch(start = CoroutineStart.LAZY) {
                        try {
                            streamInstall(context, vm, item) { progress = it }
                            vm.back()
                        } catch (e: CancellationException) {
                            throw e
                        } catch (_: Exception) {
                            failed = true
                        } finally { running = null }
                    }
                    running = job
                    job.start()
                }
            }, enabled = running == null) {
                Text(stringResource(if (allowed) R.string.install_apk else R.string.open_settings))
            }
        },
        dismissButton = { TextButton(cancel) { Text(stringResource(R.string.cancel)) } })
}
