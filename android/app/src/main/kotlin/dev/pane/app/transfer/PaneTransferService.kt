package dev.pane.app.transfer

import android.app.*
import android.content.Context
import android.content.Intent
import android.os.IBinder
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.ui.Transfer
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.MutableStateFlow

/** The ViewModel owns the guarded connection. This foreground service owns its notification.
 * A cold service start never reconstructs credentials or starts a new transfer. */
class PaneTransferService : Service() {
    companion object {
        private const val CHANNEL = "transfers"
        private const val NOTIFICATION = 241
        private const val CANCEL = "dev.pane.app.CANCEL_TRANSFER"
        private data class Active(val token: Int, val item: Transfer, val cancel: () -> Unit)
        private var serial = 0
        private val active = MutableStateFlow<Active?>(null)

        internal fun start(context: Context, item: Transfer, cancel: () -> Unit): Int {
            val token = ++serial
            active.value = Active(token, item, cancel)
            try {
                context.startForegroundService(Intent(context, PaneTransferService::class.java))
            } catch (e: RuntimeException) {
                active.value = null
                throw e
            }
            return token
        }

        internal fun update(token: Int, item: Transfer) {
            val current = active.value ?: return
            if (current.token == token) active.value = current.copy(item = item)
        }

        internal fun finish(token: Int) {
            if (active.value?.token == token) active.value = null
        }
    }

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private var updates: Job? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        getSystemService(NotificationManager::class.java).createNotificationChannel(
            NotificationChannel(CHANNEL, getString(R.string.transfer_channel), NotificationManager.IMPORTANCE_LOW))
    }

    private fun notification(current: Active?): Notification {
        val open = PendingIntent.getActivity(this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE)
        val builder = Notification.Builder(this, CHANNEL).setSmallIcon(R.drawable.pane)
            .setContentIntent(open).setContentTitle(getString(R.string.transfer_channel))
            .setOngoing(true).setOnlyAlertOnce(true).setVisibility(Notification.VISIBILITY_PRIVATE)
            .setCategory(Notification.CATEGORY_PROGRESS)
        if (current != null) {
            val item = current.item
            val percent = if (item.size > 0) (item.done * 100.0 / item.size).toInt().coerceIn(0, 100) else 0
            val cancel = PendingIntent.getService(this, current.token,
                Intent(this, PaneTransferService::class.java).setAction(CANCEL).putExtra("token", current.token),
                PendingIntent.FLAG_IMMUTABLE)
            builder.setContentTitle(item.name.ifBlank { getString(R.string.transfer_channel) })
                .setContentText(getString(R.string.transfer_notification, item.index, item.count, percent))
                .setProgress(100, percent, item.size <= 0)
                .addAction(Notification.Action.Builder(null, getString(R.string.cancel), cancel).build())
        }
        return builder.build()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val current = active.value
        if (intent?.action == CANCEL && current?.token == intent.getIntExtra("token", -1)) current?.cancel?.invoke()
        updates?.cancel()
        startForeground(NOTIFICATION, notification(active.value))
        updates = scope.launch {
            active.collect { status ->
                if (status == null) {
                    stopForeground(STOP_FOREGROUND_REMOVE)
                    stopSelf(startId)
                    cancel()
                } else {
                    startForeground(NOTIFICATION, notification(status))
                    delay(350)
                }
            }
        }
        return START_NOT_STICKY
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        active.value?.cancel?.invoke()
        stopSelf()
    }

    override fun onDestroy() {
        scope.cancel()
        super.onDestroy()
    }
}
