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
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.detectDragGestures
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.*
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalWindowInfo
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.media3.common.Player
import androidx.media3.ui.AspectRatioFrameLayout
import androidx.media3.ui.PlayerView
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.api.Quality
import dev.pane.app.player.PlaybackController
import kotlinx.coroutines.delay
import kotlin.math.abs
import kotlin.math.roundToInt
import kotlin.math.roundToLong

private enum class Menu { QUALITY, SPEED }
private val speeds = listOf(.5f, .75f, 1f, 1.25f, 1.5f, 2f, 2.5f, 3f)
private fun speedLabel(speed: Float) = speed.toString().removeSuffix(".0") + "×"

@Composable internal fun PlayerScreen(
    activity: MainActivity, controller: PlaybackController, pip: Boolean, vm: LanViewModel
) {
    val player = controller.player
    val movie = controller.movie ?: return
    val duration = movie.duration
    val window = activity.window
    val landscape = LocalConfiguration.current.orientation == Configuration.ORIENTATION_LANDSCAPE
    val audio = remember { activity.getSystemService(Context.AUDIO_SERVICE) as AudioManager }
    var position by remember { mutableLongStateOf(player.currentPosition) }
    var playing by remember { mutableStateOf(player.playWhenReady) }
    var waiting by remember { mutableStateOf(true) }
    var ready by remember(movie) { mutableStateOf(false) }
    var quality by remember { mutableStateOf(Quality.ORIGINAL) }
    var speed by remember { mutableFloatStateOf(player.playbackParameters.speed) }
    var muted by remember { mutableStateOf(player.volume == 0f) }
    var preview by remember { mutableStateOf<Long?>(null) }
    var adjustment by remember { mutableStateOf<String?>(null) }
    var visible by remember { mutableStateOf(true) }
    var locked by remember { mutableStateOf(false) }
    var menu by remember { mutableStateOf<Menu?>(null) }
    var interaction by remember { mutableIntStateOf(0) }
    var boostFrom by remember { mutableStateOf<Float?>(null) }
    var badge by remember { mutableStateOf<String?>(null) }
    var side by remember { mutableIntStateOf(0) }
    Immersive(activity, !pip)
    DisposableEffect(activity) {
        val brightness = window.attributes.screenBrightness
        val oldOrientation = activity.requestedOrientation
        onDispose {
            window.attributes = window.attributes.apply { screenBrightness = brightness }
            activity.requestedOrientation = oldOrientation
        }
    }
    LaunchedEffect(movie) {
        while (true) {
            position = player.currentPosition.coerceIn(0, duration)
            waiting = player.playbackState == Player.STATE_BUFFERING
            playing = player.playWhenReady && player.playbackState != Player.STATE_ENDED
            if (player.playbackState == Player.STATE_READY) ready = true
            speed = player.playbackParameters.speed
            quality = player.clock?.quality ?: Quality.ORIGINAL
            muted = player.volume == 0f
            delay(200)
        }
    }
    if (ready) LaunchedEffect(movie) { vm.loadFilmstrip(movie) }

    fun show() { visible = true; interaction++ }
    fun hint(text: String, direction: Int = 0) {
        badge = text
        side = direction
        interaction++
    }
    fun seek(at: Long) {
        position = at.coerceIn(0, duration)
        player.seekTo(position)
        interaction++
    }
    fun jump(direction: Int) {
        seek(player.currentPosition + direction * 10_000L)
        hint(activity.getString(if (direction < 0) R.string.seek_back else R.string.seek_forward), direction)
    }
    fun toggle() {
        if (playing) player.pause() else {
            if (player.playbackState == Player.STATE_ENDED) seek(0)
            player.play()
        }
        playing = !playing
        show()
    }

    BackHandler(locked) { show() }
    LaunchedEffect(playing, waiting) { if ((!playing || waiting) && !locked) show() }
    LaunchedEffect(visible, playing, waiting, locked, preview, menu, interaction, boostFrom) {
        if (visible && (locked || (playing && !waiting && preview == null && menu == null && boostFrom == null))) {
            delay(3500)
            visible = false
        }
    }
    LaunchedEffect(badge, interaction) {
        if (badge != null) { delay(850); badge = null }
    }
    val scrim = Color.Black.copy(.78f)
    Box(Modifier.fillMaxSize().background(Color.Black), contentAlignment = Alignment.Center) {
        AndroidView(factory = { context ->
            PlayerView(context).apply {
                useController = false
                resizeMode = AspectRatioFrameLayout.RESIZE_MODE_FIT
                this.player = player
            }
        }, modifier = Modifier.fillMaxSize(), onRelease = { it.player = null })
        if (pip) return@Box
        Box(Modifier.fillMaxSize().pointerInput(player, locked) {
            if (locked) detectTapGestures { show() }
            else detectTapGestures(
                onTap = { if (visible) visible = false else show() },
                onDoubleTap = {
                    when {
                        it.x < size.width / 3f -> jump(-1)
                        it.x > size.width * 2f / 3 -> jump(1)
                        else -> toggle()
                    }
                },
                onLongPress = {
                    if (player.isPlaying && boostFrom == null) {
                        boostFrom = player.playbackParameters.speed
                        player.setPlaybackSpeed(2f)
                    }
                },
                onPress = {
                    try { tryAwaitRelease() }
                    finally {
                        boostFrom?.let { player.setPlaybackSpeed(it) }
                        boostFrom = null
                    }
                }
            )
        }.pointerInput(player, locked) {
            if (locked) return@pointerInput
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
            }, onDragEnd = {
                preview?.let(::seek)
                preview = null
                adjustment = null
            }, onDragCancel = { preview = null; adjustment = null }) { change, drag ->
                change.consume()
                dx += drag.x
                dy -= drag.y
                if (horizontal == null) horizontal = abs(dx) >= abs(dy)
                if (horizontal == true) {
                    visible = true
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
        CompositionLocalProvider(LocalContentColor provides Color.White) {
            if (waiting && preview == null) {
                CircularProgressIndicator(Modifier.offset {
                    IntOffset(0, if (visible) (-54).dp.roundToPx() else 0)
                }.size(28.dp),
                    color = Color.White, strokeWidth = 2.dp)
            }
            if (visible && locked) {
                GlyphButton(Glyph.Unlock, R.string.unlock_controls, Modifier.background(scrim, CircleShape)) {
                    locked = false
                    show()
                }
            } else if (visible) {
                Row(Modifier.align(Alignment.TopCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(listOf(scrim, Color.Transparent)))
                    .safeDrawingPadding().padding(8.dp, 6.dp, 8.dp, 24.dp), verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.back, click = vm::back)
                    Text(movie.path.substringAfterLast('/'), Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis)
                    GlyphButton(Glyph.Lock, R.string.lock_controls) { locked = true; visible = false }
                    GlyphButton(Glyph.Rotate, R.string.rotate_screen) {
                        activity.requestedOrientation = if (landscape) ActivityInfo.SCREEN_ORIENTATION_SENSOR_PORTRAIT
                            else ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
                        show()
                    }
                    if (activity.packageManager.hasSystemFeature(PackageManager.FEATURE_PICTURE_IN_PICTURE)) {
                        GlyphButton(Glyph.Pip, R.string.pip) {
                            val params = PictureInPictureParams.Builder().apply {
                                val rect = Rect()
                                if (window.decorView.getGlobalVisibleRect(rect)) setSourceRectHint(rect)
                                // Authentication shares this activity. Only an explicit tap on a movie may enter PiP.
                                if (Build.VERSION.SDK_INT >= 31) setAutoEnterEnabled(false)
                            }.build()
                            if (!runCatching { activity.enterPictureInPictureMode(params) }.getOrDefault(false))
                                hint(activity.getString(R.string.pip_unavailable))
                        }
                    }
                }
                if (preview == null) {
                    Row(horizontalArrangement = Arrangement.spacedBy(26.dp), verticalAlignment = Alignment.CenterVertically) {
                        SkipButton(false) { jump(-1) }
                        IconButton(::toggle, Modifier.size(68.dp).background(Color.Black.copy(.42f), CircleShape)) {
                            Icon((if (playing) Glyph.Pause else Glyph.Play).image,
                                stringResource(if (playing) R.string.pause else R.string.play), Modifier.size(36.dp))
                        }
                        SkipButton(true) { jump(1) }
                    }
                }
                Column(Modifier.align(Alignment.BottomCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(listOf(Color.Transparent, scrim)))
                    .safeDrawingPadding().padding(16.dp, 14.dp, 16.dp, 8.dp)) {
                    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                        val separate = LocalWindowInfo.current.containerSize.width <
                            with(LocalDensity.current) { 360.dp.toPx() * fontScale }
                        Text(stamp(preview ?: position) + (if (separate) "\n" else " / ") + stamp(duration),
                            Modifier.weight(1f), fontFamily = FontFamily.Monospace, fontSize = 12.sp,
                            lineHeight = 16.sp, maxLines = 2)
                        GlyphButton(if (muted) Glyph.Muted else Glyph.Sound, if (muted) R.string.unmute else R.string.mute) {
                            muted = !muted
                            player.volume = if (muted) 0f else 1f
                            show()
                        }
                        val labels = Quality.entries.map { stringResource(it.labelRes) }
                        Choice(labels[quality.ordinal], labels, R.string.quality_choice, menu == Menu.QUALITY,
                            { menu = if (it) Menu.QUALITY else null; show() }) { controller.quality(Quality.entries[it]) }
                        Spacer(Modifier.width(6.dp))
                        Choice(speedLabel(speed), speeds.map(::speedLabel), R.string.speed_choice, menu == Menu.SPEED,
                            { menu = if (it) Menu.SPEED else null; show() }) { player.setPlaybackSpeed(speeds[it]) }
                    }
                    FilmstripScrubber(vm.sprite, position, duration, preview, { preview = it }, ::seek)
                }
            }
            if (boostFrom != null) {
                Box(Modifier.align(Alignment.TopCenter).safeDrawingPadding().padding(top = 58.dp)) {
                    BadgeText(stringResource(R.string.speed_boost))
                }
            }
            if (adjustment != null) BadgeText(checkNotNull(adjustment))
            else badge?.let {
                val align = when (side) { -1 -> Alignment.CenterStart; 1 -> Alignment.CenterEnd; else -> Alignment.Center }
                Box(Modifier.align(align).padding(horizontal = 24.dp)) { BadgeText(it) }
            }
        }
    }
}

@Composable private fun BadgeText(label: String) {
    Surface(color = Color.Black.copy(.72f), shape = CircleShape) {
        Text(label, Modifier.padding(16.dp, 9.dp), color = Color.White, style = MaterialTheme.typography.labelLarge)
    }
}

@Composable private fun SkipButton(forward: Boolean, click: () -> Unit) {
    IconButton(click, Modifier.size(52.dp).background(Color.Black.copy(.42f), CircleShape)) {
        Box(contentAlignment = Alignment.Center) {
            Icon((if (forward) Glyph.Forward else Glyph.Rewind).image,
                stringResource(if (forward) R.string.seek_forward else R.string.seek_back), Modifier.size(32.dp))
            Text("10", Modifier.padding(top = 3.dp), fontSize = 11.sp)
        }
    }
}

@Composable private fun Choice(label: String, choices: List<String>, description: Int, expanded: Boolean,
                               expand: (Boolean) -> Unit, select: (Int) -> Unit) {
    val text = stringResource(description, label)
    Box {
        Surface({ expand(true) }, Modifier.semantics { contentDescription = text },
            color = Color.White.copy(.19f), shape = RoundedCornerShape(20.dp)) {
            Text(label, Modifier.padding(horizontal = 12.dp, vertical = 8.dp), color = Color.White,
                style = MaterialTheme.typography.labelLarge)
        }
        DropdownMenu(expanded, { expand(false) }) {
            choices.forEachIndexed { index, value ->
                DropdownMenuItem(text = { Text(value) }, onClick = { expand(false); select(index) })
            }
        }
    }
}
