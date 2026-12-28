package dev.pane.app.ui

import androidx.compose.animation.core.animateDpAsState
import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.Text
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.shadow
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.*
import androidx.compose.ui.graphics.drawscope.DrawScope
import androidx.compose.ui.graphics.drawscope.clipRect
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.*
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.*
import dev.pane.app.R
import java.util.Locale
import kotlin.math.roundToInt
import kotlin.math.roundToLong

internal fun stamp(ms: Long) = String.format(Locale.ROOT, "%d:%02d:%02d", ms / 3600000, ms / 60000 % 60, ms / 1000 % 60)

internal data class FrameRect(val left: Int, val top: Int, val width: Int, val height: Int)

internal fun frameIndex(times: List<Long>, ms: Long): Int {
    // Samples may be unevenly spaced. Use the most recent timestamp at or before the playhead.
    val index = times.binarySearch(ms)
    return if (index >= 0) index else (-index - 2).coerceAtLeast(0)
}

internal fun frameRect(index: Int, columns: Int, width: Int, height: Int) =
    FrameRect(index % columns * width, index / columns * height, width, height)

private fun DrawScope.frame(sprite: Sprite, index: Int, x: Int, width: Int, fit: Boolean) {
    val rect = frameRect(index, sprite.columns, sprite.width, sprite.height)
    val ratioX = width.toFloat() / rect.width
    val ratioY = size.height / rect.height
    val ratio = if (fit) minOf(ratioX, ratioY) else maxOf(ratioX, ratioY)
    val w = (rect.width * ratio).roundToInt().coerceAtLeast(1)
    val h = (rect.height * ratio).roundToInt().coerceAtLeast(1)
    clipRect(left = x.toFloat(), right = (x + width).toFloat()) {
        drawImage(sprite.bitmap, srcOffset = IntOffset(rect.left, rect.top), srcSize = IntSize(rect.width, rect.height),
            dstOffset = IntOffset(x + (width - w) / 2, (size.height.toInt() - h) / 2), dstSize = IntSize(w, h),
            filterQuality = FilterQuality.Medium)
    }
}

@Composable internal fun FilmstripScrubber(
    sprite: Sprite?, position: Long, duration: Long, preview: Long?,
    update: (Long?) -> Unit, seek: (Long) -> Unit
) {
    val current = preview ?: position
    val fraction = (current.toDouble() / duration).toFloat().coerceIn(0f, 1f)
    val height by animateDpAsState(if (preview == null) 34.dp else 50.dp, label = "strip")
    val haptics = LocalHapticFeedback.current
    val index = if (preview != null && sprite != null) frameIndex(sprite.times, preview) else null
    var previous by remember(sprite) { mutableStateOf<Int?>(null) }
    LaunchedEffect(index) {
        if (index != null && previous != null && previous != index)
            haptics.performHapticFeedback(HapticFeedbackType.TextHandleMove)
        previous = index
    }
    val label = stringResource(R.string.scrub)
    val latestUpdate by rememberUpdatedState(update)
    val latestSeek by rememberUpdatedState(seek)
    BoxWithConstraints(Modifier.fillMaxWidth().height(60.dp).semantics {
        contentDescription = label
        stateDescription = stamp(current)
        progressBarRangeInfo = ProgressBarRangeInfo(fraction, 0f..1f)
        setProgress { seek((duration.toDouble() * it.coerceIn(0f, 1f)).roundToLong()); true }
    }.pointerInput(duration) {
        awaitEachGesture {
            val down = awaitFirstDown()
            down.consume()
            fun target(x: Float) = (duration * (x.toDouble() / size.width).coerceIn(0.0, 1.0)).roundToLong()
            latestUpdate(target(down.position.x))
            try {
                while (true) {
                    val change = awaitPointerEvent().changes.firstOrNull { it.id == down.id } ?: break
                    if (change.isConsumed) break
                    change.consume()
                    val time = target(change.position.x)
                    if (!change.pressed) {
                        latestSeek(time)
                        break
                    }
                    latestUpdate(time)
                }
            } finally { latestUpdate(null) }
        }
    }, contentAlignment = Alignment.CenterStart) {
        val track = if (sprite != null) height else 7.dp
        Canvas(Modifier.fillMaxWidth().height(track).clip(RoundedCornerShape(9.dp)).background(Color(0xff48484c))) {
            val width = size.width
            if (sprite == null) {
                drawRect(Color.White, size = Size(width * fraction, size.height))
            } else {
                val count = (width / 42.dp.toPx()).roundToInt().coerceIn(1, sprite.times.size)
                for (i in 0 until count) {
                    val left = (i * width / count).roundToInt()
                    val right = ((i + 1) * width / count).roundToInt()
                    val sample = (i * sprite.times.lastIndex.toFloat() / (count - 1).coerceAtLeast(1)).roundToInt()
                    frame(sprite, sample, left, right - left, false)
                }
                drawRect(Color.Black.copy(.32f), topLeft = Offset(width * fraction, 0f),
                    size = Size(width * (1f - fraction), size.height))
            }
        }
        Box(Modifier.offset(x = (maxWidth - 4.dp) * fraction)
            .size(4.dp, if (sprite == null) 24.dp else height + 8.dp)
            .shadow(4.dp, RoundedCornerShape(3.dp)).background(Color.White, RoundedCornerShape(3.dp)))
        if (preview != null) {
            val card = minOf(maxWidth, 176.dp)
            val left = (maxWidth * fraction - card / 2).coerceIn(0.dp, maxWidth - card)
            val shape = RoundedCornerShape(14.dp)
            Column(Modifier.align(Alignment.BottomStart).offset(x = left, y = (-66).dp)
                .width(card).wrapContentHeight(Alignment.Bottom, unbounded = true).height(if (sprite == null) 32.dp else 126.dp)
                .shadow(14.dp, shape).clip(shape).background(Color(0xff17171a))
                .border(1.dp, Color.White.copy(.75f), shape),
                horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.Center) {
                if (sprite != null && index != null) Canvas(Modifier.fillMaxWidth().weight(1f)) {
                    frame(sprite, index, 0, size.width.roundToInt(), true)
                }
                Text(stamp(preview) + " / " + stamp(duration), Modifier.padding(vertical = 6.dp),
                    fontFamily = FontFamily.Monospace, fontSize = 12.sp, color = Color.White, maxLines = 1)
            }
        }
    }
}
