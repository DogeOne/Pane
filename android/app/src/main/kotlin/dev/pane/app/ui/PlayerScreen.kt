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
import androidx.compose.animation.core.animateDpAsState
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
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalWindowInfo
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.media3.common.Player
import androidx.media3.common.util.Util
import androidx.media3.ui.AspectRatioFrameLayout
import androidx.media3.ui.PlayerView
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.api.Quality
import dev.pane.app.api.Track
import dev.pane.app.data.PlayerPreferences
import dev.pane.app.data.ScrubberMode
import dev.pane.app.player.Movie
import dev.pane.app.player.PlaybackController
import dev.pane.app.player.SleepTimer
import dev.pane.app.player.SubtitleCue
import dev.pane.app.player.CaptionIndex
import dev.pane.app.data.CaptionSize
import dev.pane.app.data.Framing
import android.util.Rational
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext
import java.util.Locale
import kotlin.math.abs
import kotlin.math.roundToInt
import kotlin.math.roundToLong

private enum class Menu { QUALITY, SPEED, AUDIO, SUBTITLES, FRAMING, SLEEP }

internal fun resizeMode(framing: Framing, pip: Boolean) = when (if (pip) Framing.FIT else framing) {
    Framing.FIT -> AspectRatioFrameLayout.RESIZE_MODE_FIT
    Framing.ZOOM -> AspectRatioFrameLayout.RESIZE_MODE_ZOOM
    Framing.FILL -> AspectRatioFrameLayout.RESIZE_MODE_FILL
}

internal fun pipRatio(width: Int, height: Int, pixelRatio: Float): Rational? {
    if (width <= 0 || height <= 0 || !pixelRatio.isFinite() || pixelRatio <= 0) return null
    val ratio = width.toDouble() * pixelRatio / height
    if (ratio !in (1.0 / 2.39)..2.39) return null
    return if (pixelRatio == 1f) Rational(width, height) else Rational((ratio * 10000).roundToInt(), 10000)
}

private class CaptionStyle(val prefs: PlayerPreferences) {
    var size by mutableStateOf(prefs.captionSize)
    var background by mutableStateOf(prefs.captionBackground)
}

private val speeds = listOf(.5f, .75f, 1f, 1.25f, 1.5f, 2f, 2.5f, 3f)
private fun speedLabel(speed: Float) = speed.toString().removeSuffix(".0") + "×"

@Composable internal fun PlayerScreen(
    activity: MainActivity, controller: PlaybackController, pip: Boolean, vm: LanViewModel
) {
    val player = controller.player
    val movie = controller.movie ?: return
    if (movie.audioOnly) return key(movie) { AudioPlayer(movie, controller, vm::back) }
    val duration = movie.duration
    val preferences = remember(activity) { PlayerPreferences(activity) }
    var framing by remember(preferences) { mutableStateOf(preferences.framing) }
    val captions = remember(preferences) { CaptionStyle(preferences) }
    var scrubberMode by remember(preferences) { mutableStateOf(preferences.scrubberMode) }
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
    var controlsHeight by remember { mutableIntStateOf(0) }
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
    val windowSpec = if (scrubberMode == ScrubberMode.CENTERED_SCROLL && vm.overviewAttempted && !pip)
        planFilmstripWindow(duration, preview ?: position, vm.sprite?.times?.size ?: 0) else null
    LaunchedEffect(movie, windowSpec) {
        if (windowSpec == null) vm.cancelFilmstripWindow()
        else vm.requestFilmstripWindow(movie, preview ?: position, if (preview == null) 0L else 180L)
    }

    fun show() { visible = true; interaction++ }
    fun hint(text: String, direction: Int = 0) {
        badge = text
        side = direction
        interaction++
    }
    LaunchedEffect(controller.subtitleUnavailable) {
        if (controller.subtitleUnavailable) hint(activity.getString(R.string.subtitle_unavailable))
    }
    fun seek(at: Long) {
        position = at.coerceIn(0, duration)
        player.seekTo(position)
        interaction++
    }
    fun jump(direction: Int) {
        player.skip(direction > 0)
        position = player.currentPosition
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
                this.player = player
            }
        }, modifier = Modifier.fillMaxSize(), onRelease = { it.player = null }, update = {
            it.resizeMode = resizeMode(framing, pip)
        })
        if (preview == null && controller.activeSubtitleCues.isNotEmpty()) {
            Captions(player, controller.activeSubtitleCues, if (visible && !locked && !pip) controlsHeight else 0,
                pip, captions, Modifier.align(Alignment.BottomCenter))
        }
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
                    Text(movie.path.substringAfterLast('/'), Modifier.weight(1f).basicMarquee(), maxLines = 1)
                    val fullBar = scrubberMode == ScrubberMode.FULL_BAR
                    val switchLabel = if (fullBar) R.string.centered_timeline else R.string.full_bar
                    GlyphButton(if (fullBar) Glyph.CenteredTimeline else Glyph.FullBar, switchLabel) {
                        scrubberMode = if (fullBar) ScrubberMode.CENTERED_SCROLL else ScrubberMode.FULL_BAR
                        preferences.scrubberMode = scrubberMode
                        hint(activity.getString(switchLabel))
                    }
                    GlyphButton(Glyph.Lock, R.string.lock_controls) { locked = true; visible = false }
                    GlyphButton(Glyph.Rotate, R.string.rotate_screen) {
                        activity.requestedOrientation = if (landscape) ActivityInfo.SCREEN_ORIENTATION_SENSOR_PORTRAIT
                            else ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
                        show()
                    }
                    if (activity.packageManager.hasSystemFeature(PackageManager.FEATURE_PICTURE_IN_PICTURE)) {
                        GlyphButton(Glyph.Pip, R.string.pip) {
                            val params = PictureInPictureParams.Builder().apply {
                                val size = player.videoSize
                                pipRatio(size.width, size.height, size.pixelWidthHeightRatio)?.let { setAspectRatio(it) }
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
                    val lift = landscape && controller.activeSubtitleCues.isNotEmpty()
                    Row(Modifier.offset(y = if (lift) (-48).dp else 0.dp),
                        horizontalArrangement = Arrangement.spacedBy(26.dp), verticalAlignment = Alignment.CenterVertically) {
                        SkipButton(false) { jump(-1) }
                        IconButton(::toggle, Modifier.size(68.dp).background(Color.Black.copy(.42f), CircleShape)) {
                            Icon((if (playing) Glyph.Pause else Glyph.Play).image,
                                stringResource(if (playing) R.string.pause else R.string.play), Modifier.size(36.dp))
                        }
                        SkipButton(true) { jump(1) }
                    }
                }
                Column(Modifier.align(Alignment.BottomCenter).fillMaxWidth().onSizeChanged { controlsHeight = it.height }
                    .background(Brush.verticalGradient(listOf(Color.Transparent, scrim)))
                    .windowInsetsPadding(WindowInsets.safeDrawing.only(WindowInsetsSides.Horizontal + WindowInsetsSides.Bottom))
                    .padding(16.dp, 14.dp, 16.dp, 8.dp)) {
                    val width = with(LocalDensity.current) { LocalWindowInfo.current.containerSize.width.toDp() / fontScale }
                    val hasTracks = movie.audioTracks.isNotEmpty() || controller.subtitleTracks.isNotEmpty()
                    val inline = width >= 580.dp
                    val open: (Menu?) -> Unit = { menu = it; show() }
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(6.dp, Alignment.End),
                        verticalAlignment = Alignment.CenterVertically) {
                        TimerChoice(controller, duration - position, menu == Menu.SLEEP, open)
                        val modes = listOf(stringResource(R.string.frame_fit), stringResource(R.string.frame_zoom),
                            stringResource(R.string.frame_fill))
                        Choice(modes[framing.ordinal], modes, R.string.frame_choice, menu == Menu.FRAMING,
                            { open(if (it) Menu.FRAMING else null) }) {
                            framing = Framing.entries[it]
                            preferences.framing = framing
                        }
                        if (hasTracks && !inline) TrackChoices(movie, controller, menu, open, captions)
                    }
                    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                        val separate = width < 360.dp || (hasTracks && inline && width < 740.dp)
                        Text(stamp(preview ?: position) + (if (separate) "\n" else " / ") + stamp(duration),
                            Modifier.weight(1f), fontFamily = FontFamily.Monospace, fontSize = 12.sp,
                            lineHeight = 16.sp, maxLines = 2)
                        MuteButton(player, muted) { muted = it; show() }
                        if (hasTracks && inline) {
                            TrackChoices(movie, controller, menu, open, captions)
                            Spacer(Modifier.width(6.dp))
                        }
                        val labels = Quality.entries.map { stringResource(it.labelRes) }
                        Choice(labels[quality.ordinal], labels, R.string.quality_choice, menu == Menu.QUALITY,
                            { menu = if (it) Menu.QUALITY else null; show() }) { controller.quality(Quality.entries[it]) }
                        Spacer(Modifier.width(6.dp))
                        Choice(speedLabel(speed), speeds.map(::speedLabel), R.string.speed_choice, menu == Menu.SPEED,
                            { menu = if (it) Menu.SPEED else null; show() }) { player.setPlaybackSpeed(speeds[it]) }
                    }
                    FilmstripScrubber(vm.sprite, position, duration, preview, { preview = it }, ::seek, scrubberMode, vm.spriteChunks)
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

@Composable private fun MuteButton(player: Player, muted: Boolean, changed: (Boolean) -> Unit) {
    GlyphButton(if (muted) Glyph.Muted else Glyph.Sound, if (muted) R.string.unmute else R.string.mute) {
        player.volume = if (muted) 1f else 0f
        changed(!muted)
    }
}

@Composable private fun TimerChoice(controller: PlaybackController, itemRemaining: Long, expanded: Boolean,
                                    open: (Menu?) -> Unit) {
    val timer = controller.sleepTimer
    val title = stringResource(R.string.sleep_timer)
    Box {
        Surface({ open(Menu.SLEEP) }, color = Color.White.copy(.19f), shape = CircleShape) {
            Row(Modifier.padding(horizontal = 10.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(5.dp)) {
                Icon(Glyph.Timer.image, title, Modifier.size(18.dp), tint = Color.White)
                if (timer != SleepTimer.OFF) {
                    val remaining = if (timer == SleepTimer.END_OF_ITEM) itemRemaining else controller.sleepRemainingMs
                    val label = if (remaining <= 0) stringResource(R.string.end_of_item)
                        else stamp(remaining + 999).removePrefix("0:")
                    Text(label, style = MaterialTheme.typography.labelMedium, color = Color.White, maxLines = 1)
                }
            }
        }
        DropdownMenu(expanded, { open(null) }) {
            Text(title, Modifier.padding(horizontal = 16.dp, vertical = 8.dp), style = MaterialTheme.typography.titleSmall)
            SleepTimer.entries.forEach { value ->
                val label = when (value) {
                    SleepTimer.OFF -> stringResource(R.string.sleep_off)
                    SleepTimer.END_OF_ITEM -> stringResource(R.string.end_of_item)
                    else -> stringResource(R.string.sleep_minutes, value.minutes)
                }
                DropdownMenuItem(text = { Text(label) }, trailingIcon = {
                    if (timer == value) Icon(Glyph.Check.image, null)
                }, onClick = { open(null); controller.setTimer(value) })
            }
        }
    }
}

@Composable private fun AudioPlayer(movie: Movie, controller: PlaybackController, back: () -> Unit) {
    val player = controller.player
    var position by remember { mutableLongStateOf(0L) }
    var duration by remember { mutableLongStateOf(0L) }
    var playing by remember { mutableStateOf(false) }
    var muted by remember(player) { mutableStateOf(player.volume == 0f) }
    var buffering by remember { mutableStateOf(true) }
    var seek by remember { mutableStateOf<Long?>(null) }
    var speed by remember { mutableFloatStateOf(player.playbackParameters.speed) }
    var menu by remember { mutableStateOf<Menu?>(null) }
    LaunchedEffect(player) {
        while (true) {
            position = player.currentPosition.coerceAtLeast(0)
            duration = player.duration.coerceAtLeast(0)
            muted = player.volume == 0f
            playing = player.playWhenReady && player.playbackState != Player.STATE_ENDED
            buffering = player.playbackState == Player.STATE_BUFFERING
            speed = player.playbackParameters.speed
            delay(200)
        }
    }
    Box(Modifier.fillMaxSize().background(Brush.verticalGradient(
        listOf(Color(0xff383360), Color(0xff152b3d), Color(0xff103a39))))) {
        CompositionLocalProvider(LocalContentColor provides Color.White) {
            Column(Modifier.fillMaxSize().safeDrawingPadding().verticalScroll(rememberScrollState()).padding(20.dp),
                horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.spacedBy(16.dp)) {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.back, click = back)
                    Text(stringResource(R.string.audio_player), Modifier.weight(1f), maxLines = 1,
                        overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleMedium)
                    TimerChoice(controller, duration - position, menu == Menu.SLEEP) { menu = it }
                    MuteButton(player, muted) { muted = it }
                    Choice(speedLabel(speed), speeds.map(::speedLabel), R.string.speed_choice, menu == Menu.SPEED,
                        { menu = if (it) Menu.SPEED else null }) { player.setPlaybackSpeed(speeds[it]) }
                }
                FileTypeIcon(FileKind.AUDIO, Modifier.widthIn(max = 280.dp).fillMaxWidth(.75f).aspectRatio(1f))
                Row(Modifier.fillMaxWidth()) {
                    Text(movie.path.substringAfterLast('/'), Modifier.weight(1f).basicMarquee(), maxLines = 1,
                        textAlign = TextAlign.Center, style = MaterialTheme.typography.headlineSmall)
                }
                if (controller.queueIndex >= 0) {
                    val index = controller.queueIndex
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(16.dp)) {
                        GlyphButton(Glyph.Previous, R.string.previous_track, enabled = index > 0) { controller.moveAudio(-1) }
                        Text("${index + 1} / ${controller.queueSize}", style = MaterialTheme.typography.labelLarge)
                        GlyphButton(Glyph.Next, R.string.next_track, enabled = index + 1 < controller.queueSize) {
                            controller.moveAudio(1)
                        }
                    }
                }
                Column {
                    if (duration > 0) Slider((seek ?: position).toFloat(), { seek = it.toLong() },
                        valueRange = 0f..duration.toFloat(), onValueChangeFinished = {
                            seek?.let { player.seekTo(it) }
                            seek = null
                        }, colors = SliderDefaults.colors(thumbColor = Color.White, activeTrackColor = Color(0xff74e6cf)))
                    else if (buffering) LinearProgressIndicator(Modifier.fillMaxWidth())
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                        Text(stamp(seek ?: position))
                        if (duration > 0) Text(stamp(duration))
                    }
                }
                Row(horizontalArrangement = Arrangement.spacedBy(22.dp), verticalAlignment = Alignment.CenterVertically) {
                    SkipButton(false) { player.skip(false) }
                    FilledIconButton({
                        if (playing) player.pause() else {
                            if (player.playbackState == Player.STATE_ENDED) player.seekTo(0)
                            player.play()
                        }
                    }, Modifier.size(72.dp)) {
                        Icon((if (playing) Glyph.Pause else Glyph.Play).image,
                            stringResource(if (playing) R.string.pause else R.string.play), Modifier.size(38.dp))
                    }
                    SkipButton(true) { if (duration > 0) player.skip(true) }
                }
            }
        }
    }
}

@Composable private fun Captions(player: Player, cues: List<SubtitleCue>, controlsHeight: Int, pip: Boolean,
                                 style: CaptionStyle, modifier: Modifier) {
    var text by remember(cues) { mutableStateOf("") }
    LaunchedEffect(player, cues) {
        val index = withContext(Dispatchers.Default) { CaptionIndex(cues) }
        var previous = emptyList<SubtitleCue>()
        while (true) {
            val active = index.at(player.currentPosition)
            if (active !== previous) {
                text = active.joinToString("\n") { it.text }
                previous = active
            }
            delay(if (player.isPlaying) 50L else 150L)
        }
    }
    val inset by animateDpAsState(when {
        pip -> 6.dp
        controlsHeight == 0 -> 24.dp
        else -> with(LocalDensity.current) { controlsHeight.toDp() }
    }, label = "captions")
    if (text.isNotBlank()) {
        Text(text, modifier.padding(bottom = inset).padding(horizontal = if (pip) 6.dp else 20.dp)
            .background(Color.Black.copy(if (style.background) .72f else 0f), RoundedCornerShape(12.dp))
            .padding(horizontal = if (pip) 6.dp else 14.dp, vertical = if (pip) 2.dp else 6.dp),
            color = Color.White, textAlign = TextAlign.Center, fontWeight = FontWeight.Medium,
            fontSize = if (pip) 12.sp else style.size.sp.sp, lineHeight = if (pip) 15.sp else (style.size.sp + 6).sp)
    }
}

internal fun trackLabel(track: Track, locale: Locale): String {
    track.sidecar?.let { return it.name }
    val codec = when (track.codec) {
        "hdmv_pgs_subtitle" -> "PGS"
        "dvd_subtitle" -> "DVD"
        "dvb_subtitle" -> "DVB"
        "subrip" -> "SRT"
        "webvtt" -> "WebVTT"
        "mov_text" -> "TX3G"
        else -> track.codec.uppercase(Locale.ROOT)
    }
    val language = track.language?.let { Util.normalizeLanguageCode(it) }?.takeUnless { it == "und" }
        ?.let { Locale.forLanguageTag(it).getDisplayLanguage(locale) }
    return if (language.isNullOrBlank()) codec else "$language ($codec)"
}

@Composable private fun RowScope.TrackChoices(movie: Movie, controller: PlaybackController, menu: Menu?, open: (Menu?) -> Unit, captions: CaptionStyle) {
    val locale = LocalConfiguration.current.locales[0]
    @Composable fun tracksChoice(type: Menu, tracks: List<Track>, title: Int, initial: Int,
                                 selected: String, choose: (String) -> Unit) {
        val labels = tracks.map { track ->
            val label = trackLabel(track, locale)
            if (track.subtitleKind == "bitmap") stringResource(R.string.subtitle_burn, label) else label
        }
        val counts = labels.groupingBy { it }.eachCount()
        val choices = listOf(stringResource(initial)) + labels.mapIndexed { index, label ->
            if (counts[label] == 1) label else "$label · #${tracks[index].id}"
        }
        val current = choices[tracks.indexOfFirst { it.id == selected } + 1]
        Choice(current, choices, title, menu == type, { open(if (it) type else null) },
            Modifier.weight(1f, fill = false), showTitle = true, extra = {
                if (type == Menu.SUBTITLES && tracks.any { it.subtitleKind == "text" }) {
                    HorizontalDivider()
                    val sizes = listOf(R.string.caption_small, R.string.caption_medium, R.string.caption_large)
                    CaptionSize.entries.forEach { size ->
                        DropdownMenuItem(text = { Text(stringResource(sizes[size.ordinal])) },
                            trailingIcon = { if (size == captions.size) Icon(Glyph.Check.image, null) },
                            onClick = { captions.size = size; captions.prefs.captionSize = size })
                    }
                    DropdownMenuItem(text = { Text(stringResource(R.string.caption_background)) },
                        trailingIcon = { Switch(captions.background, null) }, onClick = {
                            captions.background = !captions.background
                            captions.prefs.captionBackground = captions.background
                        })
                }
            }) { index ->
            choose(tracks.getOrNull(index - 1)?.id ?: if (type == Menu.AUDIO) "default" else "none")
        }
    }
    if (movie.audioTracks.isNotEmpty()) {
        tracksChoice(Menu.AUDIO, movie.audioTracks, R.string.audio_choice, R.string.audio_default,
            controller.selectedAudioTrackId, controller::selectAudioTrack)
    }
    if (controller.subtitleTracks.isNotEmpty()) {
        if (movie.audioTracks.isNotEmpty()) Spacer(Modifier.width(6.dp))
        tracksChoice(Menu.SUBTITLES, controller.subtitleTracks, R.string.subtitle_choice, R.string.subtitle_off,
            controller.selectedSubtitleTrackId, controller::selectSubtitleTrack)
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
                               expand: (Boolean) -> Unit, modifier: Modifier = Modifier, showTitle: Boolean = false,
                               extra: @Composable () -> Unit = {}, select: (Int) -> Unit) {
    val text = stringResource(description, label)
    Box(modifier) {
        Surface({ expand(true) }, Modifier.semantics { contentDescription = text },
            color = Color.White.copy(.19f), shape = RoundedCornerShape(20.dp)) {
            Text(if (showTitle) text else label, Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
                maxLines = 1, overflow = TextOverflow.Ellipsis, color = Color.White, style = MaterialTheme.typography.labelLarge)
        }
        DropdownMenu(expanded, { expand(false) }) {
            choices.forEachIndexed { index, value ->
                DropdownMenuItem(text = { Text(value) }, trailingIcon = {
                    if (value == label) Icon(Glyph.Check.image, null)
                }, onClick = { expand(false); select(index) })
            }
            extra()
        }
    }
}
