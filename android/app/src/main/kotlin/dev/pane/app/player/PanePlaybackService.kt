@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.player

import android.app.PendingIntent
import android.content.Intent
import android.os.Binder
import android.os.IBinder
import androidx.media3.session.MediaSession
import androidx.media3.session.MediaSessionService
import dev.pane.app.MainActivity

/** Only the authenticated in-process UI can supply a source. System controllers get transport controls. */
class PanePlaybackService : MediaSessionService() {
    companion object { internal const val LOCAL = "dev.pane.app.LOCAL_PLAYBACK" }
    private lateinit var controller: PlaybackController
    private lateinit var session: MediaSession
    internal inner class LocalBinder : Binder() {
        val playback get() = controller
    }

    override fun onCreate() {
        super.onCreate()
        controller = PlaybackController(this)
        val reopen = PendingIntent.getActivity(this, 0, Intent(this, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP), PendingIntent.FLAG_IMMUTABLE)
        session = MediaSession.Builder(this, controller.player)
            .setSessionActivity(reopen)
            .setCallback(object : MediaSession.Callback {
                override fun onConnect(session: MediaSession, controller: MediaSession.ControllerInfo):
                    MediaSession.ConnectionResult {
                    if (!controller.isTrusted) return MediaSession.ConnectionResult.reject()
                    return super.onConnect(session, controller)
                }
            }).build()
        addSession(session)
    }

    override fun onBind(intent: Intent?): IBinder? =
        if (intent?.action == LOCAL) LocalBinder() else super.onBind(intent)

    override fun onGetSession(controllerInfo: MediaSession.ControllerInfo) = session

    override fun onTaskRemoved(rootIntent: Intent?) {
        controller.finish()
        stopSelf()
    }

    override fun onDestroy() {
        session.release()
        controller.release()
        super.onDestroy()
    }
}
