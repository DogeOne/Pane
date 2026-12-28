@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.ui

import android.app.PictureInPictureParams
import android.content.Context
import android.content.pm.ActivityInfo
import android.content.pm.PackageManager
import android.content.res.Configuration
import android.graphics.Rect
import android.media.AudioManager
import android.os.Build
import android.provider.Settings
import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.detectDragGestures
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.*
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.media3.common.Player
import androidx.media3.ui.AspectRatioFrameLayout
import androidx.media3.ui.PlayerView
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.api.Quality
import dev.pane.app.player.PlaybackController
import kotlinx.coroutines.delay
import java.util.Locale
import kotlin.math.abs
import kotlin.math.roundToInt
import kotlin.math.roundToLong

private fun stamp(ms: Long) = String.format(Locale.ROOT, "%d:%02d:%02d", ms / 3600000, ms / 60000 % 60, ms / 1000 % 60)

@Composable internal fun PlayerScreen(
    activity: MainActivity, controller: PlaybackController, pip: Boolean, back: () -> Unit
) {
    val player = controller.player
    val window = activity.window
    val landscape = LocalConfiguration.current.orientation == Configuration.ORIENTATION_LANDSCAPE
    val audio = remember { activity.getSystemService(Context.AUDIO_SERVICE) as AudioManager }
    val duration = player.clock?.durationMs ?: return
    var position by remember { mutableLongStateOf(player.currentPosition) }
    var playing by remember { mutableStateOf(player.playWhenReady) }
    var waiting by remember { mutableStateOf(true) }
    var quality by remember { mutableStateOf(Quality.ORIGINAL) }
    var speed by remember { mutableFloatStateOf(player.playbackParameters.speed) }
    var preview by remember { mutableStateOf<Long?>(null) }
    var adjustment by remember { mutableStateOf<String?>(null) }
    var visible by remember { mutableStateOf(true) }
    var fullscreen by remember { mutableStateOf(true) }
    val bars = remember { WindowCompat.getInsetsController(window, window.decorView) }
    DisposableEffect(activity) {
        val brightness = window.attributes.screenBrightness
        val oldOrientation = activity.requestedOrientation
        val behavior = bars.systemBarsBehavior
        bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
        onDispose {
            window.attributes = window.attributes.apply { screenBrightness = brightness }
            bars.show(WindowInsetsCompat.Type.systemBars())
            bars.systemBarsBehavior = behavior
            activity.requestedOrientation = oldOrientation
        }
    }
    LaunchedEffect(fullscreen, pip) {
        if (!pip && fullscreen) bars.hide(WindowInsetsCompat.Type.systemBars()) else bars.show(WindowInsetsCompat.Type.systemBars())
    }
    LaunchedEffect(player) {
        while (true) {
            position = player.currentPosition.coerceIn(0, duration)
            waiting = player.playbackState == Player.STATE_BUFFERING
            playing = player.playWhenReady && player.playbackState != Player.STATE_ENDED
            speed = player.playbackParameters.speed
            quality = player.clock?.quality ?: Quality.ORIGINAL
            delay(250)
        }
    }
    fun commitSeek() {
        preview?.let(player::seekTo)
        preview = null
        adjustment = null
    }
    Box(Modifier.fillMaxSize().background(Color.Black), contentAlignment = Alignment.Center) {
        AndroidView(factory = { context ->
            PlayerView(context).apply {
                useController = false
                resizeMode = AspectRatioFrameLayout.RESIZE_MODE_FIT
                this.player = player
            }
        }, modifier = Modifier.fillMaxSize(), onRelease = { it.player = null })
        if (pip) return@Box
        Box(Modifier.fillMaxSize().pointerInput(player) { detectTapGestures { visible = !visible } }
            .pointerInput(player, duration) {
                var initial = 0L
                var left = false
                var brightness = 0f
                var volume = 0
                var horizontal: Boolean? = null
                var dx = 0f
                var dy = 0f
                val max = audio.getStreamMaxVolume(AudioManager.STREAM_MUSIC)
                detectDragGestures(onDragStart = {
                    initial = player.currentPosition
                    left = it.x < size.width / 2
                    brightness = window.attributes.screenBrightness.takeIf { b -> b >= 0 } ?:
                        (Settings.System.getInt(activity.contentResolver, Settings.System.SCREEN_BRIGHTNESS, 128) / 255f)
                    volume = audio.getStreamVolume(AudioManager.STREAM_MUSIC)
                    horizontal = null
                    dx = 0f
                    dy = 0f
                }, onDragEnd = ::commitSeek, onDragCancel = { preview = null; adjustment = null }) { change, drag ->
                    change.consume()
                    dx += drag.x
                    dy -= drag.y
                    if (horizontal == null) horizontal = abs(dx) >= abs(dy)
                    if (horizontal == true) {
                        val delta = (dx / size.width * minOf(duration, 120_000L)).roundToLong()
                        preview = (initial + delta).coerceIn(0, duration)
                    } else if (left) {
                        val value = (brightness + dy / size.height).coerceIn(.01f, 1f)
                        window.attributes = window.attributes.apply { screenBrightness = value }
                        adjustment = activity.getString(R.string.brightness, (value * 100).roundToInt())
                    } else {
                        val value = (volume + dy / size.height * max).roundToInt().coerceIn(0, max)
                        audio.setStreamVolume(AudioManager.STREAM_MUSIC, value, 0)
                        adjustment = activity.getString(R.string.volume, value, max)
                    }
                }
            })
        if (waiting) CircularProgressIndicator(color = Color.White)
        if (visible) {
            val controls = Modifier.fillMaxWidth().background(Color.Black.copy(alpha = .68f)).safeDrawingPadding()
            CompositionLocalProvider(LocalContentColor provides Color.White) {
                Row(controls.align(Alignment.TopCenter).horizontalScroll(rememberScrollState())) {
                    Control(stringResource(R.string.close), back)
                    Control(stringResource(if (fullscreen) R.string.show_bars else R.string.fullscreen)) { fullscreen = !fullscreen }
                    Control(stringResource(R.string.rotate_screen)) {
                        activity.requestedOrientation = if (landscape) ActivityInfo.SCREEN_ORIENTATION_SENSOR_PORTRAIT
                            else ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
                    }
                    if (activity.packageManager.hasSystemFeature(PackageManager.FEATURE_PICTURE_IN_PICTURE)) {
                        Control(stringResource(R.string.pip)) {
                            val params = PictureInPictureParams.Builder().apply {
                                val rect = Rect()
                                if (window.decorView.getGlobalVisibleRect(rect)) setSourceRectHint(rect)
                                // This activity also hosts authentication. PiP requires a deliberate tap on a movie.
                                if (Build.VERSION.SDK_INT >= 31) setAutoEnterEnabled(false)
                            }.build()
                            if (runCatching { activity.enterPictureInPictureMode(params) }
                                    .getOrDefault(false).not()) adjustment = activity.getString(R.string.pip_unavailable)
                        }
                    }
                }
                Column(controls.align(Alignment.BottomCenter).padding(horizontal = 12.dp)) {
                    Text(stamp(preview ?: position) + "  /  " + stamp(duration))
                    Slider(value = (preview ?: position).toFloat() / duration,
                        onValueChange = { preview = (it * duration.toDouble()).roundToLong() },
                        onValueChangeFinished = ::commitSeek)
                    Row(Modifier.horizontalScroll(rememberScrollState()), verticalAlignment = Alignment.CenterVertically) {
                        Control(stringResource(if (playing) R.string.pause else R.string.play)) {
                            if (playing) player.pause() else {
                                if (player.playbackState == Player.STATE_ENDED) player.seekTo(0)
                                player.play()
                            }
                        }
                        Control(stringResource(R.string.seek_back)) { player.seekTo(player.currentPosition - 10_000L) }
                        Control(stringResource(R.string.seek_forward)) { player.seekTo(player.currentPosition + 10_000L) }
                        val labels = Quality.entries.map { stringResource(it.labelRes) }
                        Choice(labels[quality.ordinal], labels) { controller.quality(Quality.entries[it]) }
                        val speeds = listOf(.5f, .75f, 1f, 1.25f, 1.5f, 2f, 3f)
                        Choice("${speed}×", speeds.map { "${it}×" }) { player.setPlaybackSpeed(speeds[it]) }
                    }
                }
            }
        }
        (preview?.let(::stamp) ?: adjustment)?.let {
            Surface(color = Color.Black.copy(alpha = .8f), shape = MaterialTheme.shapes.medium) {
                Text(it, Modifier.padding(16.dp), color = Color.White)
            }
        }
    }
}

@Composable private fun Control(label: String, click: () -> Unit) {
    TextButton(click) { Text(label, color = Color.White) }
}

@Composable private fun Choice(label: String, choices: List<String>, onChoice: (Int) -> Unit) {
    var expanded by remember { mutableStateOf(false) }
    Box {
        Control(label) { expanded = true }
        DropdownMenu(expanded, { expanded = false }) {
            choices.forEachIndexed { index, value ->
                DropdownMenuItem(text = { Text(value) }, onClick = { expanded = false; onChoice(index) })
            }
        }
    }
}
