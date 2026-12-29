package dev.pane.app.ui

import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.animateDpAsState
import androidx.compose.animation.core.tween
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
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.draw.shadow
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.RoundRect
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.*
import androidx.compose.ui.graphics.drawscope.DrawScope
import androidx.compose.ui.graphics.drawscope.clipPath
import androidx.compose.ui.graphics.drawscope.clipRect
import androidx.compose.ui.graphics.drawscope.translate
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.*
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.*
import dev.pane.app.R
import dev.pane.app.data.ScrubberMode
import java.util.Locale
import kotlin.math.ceil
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

private val tileWidth = 44.dp
internal const val MAX_CENTERED_TRACK_WIDTH_DP = 36_000f

internal fun centeredTrackWidthDp(
    durationMs: Long,
    viewportWidthDp: Float,
    targetTileIntervalMs: Long? = null
): Float {
    if (durationMs <= 0L) return maxOf(viewportWidthDp * .5f, 160f).coerceAtMost(MAX_CENTERED_TRACK_WIDTH_DP)
    val width = if (targetTileIntervalMs != null && targetTileIntervalMs > 0L) {
        tileWidth.value * (durationMs.toDouble() / targetTileIntervalMs.toDouble()).toFloat()
    } else {
        val minutes = durationMs / 60_000f
        when {
            minutes <= 5 -> 240f * minutes
            minutes <= 30 -> 1200f + 120f * (minutes - 5)
            minutes <= 180 -> 4200f + 60f * (minutes - 30)
            else -> 13200f + 30f * (minutes - 180)
        }
    }
    return maxOf(width, viewportWidthDp * .5f, 160f).coerceAtMost(MAX_CENTERED_TRACK_WIDTH_DP)
}

internal fun centeredDragTargetMs(startMs: Long, dx: Float, totalTrackPx: Float, durationMs: Long): Long {
    if (durationMs <= 0) return 0
    if (totalTrackPx <= 0) return startMs.coerceIn(0, durationMs)
    return (startMs - dx.toDouble() / totalTrackPx * durationMs).roundToLong().coerceIn(0, durationMs)
}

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

internal data class TrackTile(
    val sprite: Sprite,
    val frameIndex: Int,
    val startPx: Int,
    val widthPx: Int,
    val isDetailChunk: Boolean
)

internal fun layoutCenteredTiles(
    deck: FilmstripDeck,
    durationMs: Long,
    totalPx: Float,
    tilePx: Float,
    visibleStartPx: Float,
    visibleEndPx: Float
): List<TrackTile> {
    if (durationMs <= 0L || totalPx <= 0f || tilePx <= 0f || !deck.hasAny) return emptyList()
    val visStart = visibleStartPx.coerceIn(0f, totalPx)
    val visEnd = visibleEndPx.coerceIn(visStart, totalPx)
    if (visEnd <= visStart) return emptyList()

    fun timeToPx(ms: Long): Float =
        (ms.toDouble() / durationMs.toDouble() * totalPx).toFloat().coerceIn(0f, totalPx)
    fun pxToTime(px: Float): Long =
        (durationMs * (px.toDouble() / totalPx.toDouble()).coerceIn(0.0, 1.0)).roundToLong()

    val tiles = mutableListOf<TrackTile>()
    val covered = deck.chunks
        .filter { it.sprite.times.isNotEmpty() && it.endMs > it.startMs }
        .sortedBy { it.startMs }

    fun emitUniformTiles(sprite: Sprite, startPx: Float, endPx: Float, isDetail: Boolean) {
        val clipStart = maxOf(startPx, visStart)
        val clipEnd = minOf(endPx, visEnd)
        if (clipEnd <= clipStart) return
        val first = (clipStart / tilePx).toInt()
        val end = ceil(clipEnd / tilePx).toInt()
        for (i in first until end) {
            val left = maxOf(i * tilePx, startPx)
            val right = minOf((i + 1) * tilePx, endPx)
            val startInt = left.roundToInt()
            val widthInt = right.roundToInt() - startInt
            if (widthInt <= 0) continue
            val midMs = pxToTime((left + right) * 0.5f)
            tiles.add(TrackTile(sprite, frameIndex(sprite.times, midMs), startInt, widthInt, isDetail))
        }
    }

    fun emitGlobalGap(gapStartMs: Long, gapEndMs: Long) {
        if (gapEndMs <= gapStartMs) return
        val global = deck.global?.takeIf { it.times.isNotEmpty() } ?: return
        val gapStartPx = timeToPx(gapStartMs)
        val gapEndPx = timeToPx(gapEndMs)
        if (gapEndPx <= visStart || gapStartPx >= visEnd) return
        val avgGlobalPx = totalPx / global.times.size.toFloat()
        if (avgGlobalPx < tilePx) {
            emitUniformTiles(global, gapStartPx, gapEndPx, isDetail = false)
            return
        }
        val times = global.times
        val firstIdx = frameIndex(times, maxOf(gapStartMs, pxToTime(visStart)))
        for (k in firstIdx until times.size) {
            val frameStartMs = if (k == 0) 0L else times[k]
            val frameEndMs = if (k < times.lastIndex) times[k + 1] else durationMs
            if (frameStartMs >= gapEndMs) break
            val segStartMs = maxOf(frameStartMs, gapStartMs)
            val segEndMs = minOf(frameEndMs, gapEndMs)
            if (segEndMs <= segStartMs) continue
            val x0 = timeToPx(segStartMs)
            val x1 = timeToPx(segEndMs)
            if (x1 <= visStart) continue
            if (x0 >= visEnd) break
            val startInt = x0.roundToInt()
            val widthInt = x1.roundToInt() - startInt
            if (widthInt > 0) {
                tiles.add(TrackTile(global, k, startInt, widthInt, isDetailChunk = false))
            }
        }
    }

    var cursorMs = 0L
    for (chunk in covered) {
        val chunkStart = chunk.startMs.coerceIn(cursorMs, durationMs)
        val chunkEnd = chunk.endMs.coerceIn(chunkStart, durationMs)
        if (chunkStart > cursorMs) emitGlobalGap(cursorMs, chunkStart)
        if (chunkEnd > chunkStart) {
            emitUniformTiles(chunk.sprite, timeToPx(chunkStart), timeToPx(chunkEnd), isDetail = true)
            cursorMs = chunkEnd
        }
    }
    if (cursorMs < durationMs) emitGlobalGap(cursorMs, durationMs)
    return tiles
}

private fun DrawScope.centeredTrack(deck: FilmstripDeck, duration: Long, fraction: Float, total: Float, outline: Path) {
    val centerX = size.width / 2f
    val left = centerX - fraction * total
    val right = left + total
    val tile = tileWidth.toPx()
    val visStart = (-left).coerceAtLeast(0f)
    val visEnd = minOf(size.width - left, total)
    outline.reset()
    outline.addRoundRect(RoundRect(left, 0f, right, size.height, CornerRadius(9.dp.toPx())))
    clipPath(outline) {
        drawRect(Color(0xff48484c))
        // Translate once to retain subpixel motion even when the movie advances only a few pixels per second.
        translate(left = left) {
            if (deck.hasAny) {
                val tiles = layoutCenteredTiles(deck, duration, total, tile, visStart, visEnd)
                val divider = 1.dp.toPx()
                for (item in tiles) {
                    frame(item.sprite, item.frameIndex, item.startPx, item.widthPx, false)
                    if (!item.isDetailChunk && item.startPx > 0) {
                        drawLine(Color.Black.copy(alpha = 0.25f), Offset(item.startPx.toFloat(), 0f),
                            Offset(item.startPx.toFloat(), size.height), divider)
                    }
                }
            } else {
                val first = (visStart / tile).toInt()
                val end = ceil(visEnd / tile).toInt()
                for (i in first until end) {
                    val x = i * tile
                    for (tick in 0..3) {
                        val at = x + tick * tile / 4
                        val inset = size.height * if (tick == 0) .2f else .37f
                        drawLine(Color.White.copy(.75f), Offset(at, inset), Offset(at, size.height - inset), 1.dp.toPx())
                    }
                }
            }
        }
        drawRect(Color.Black.copy(.32f), Offset(centerX, 0f), Size(centerX, size.height))
    }
    val bar = 4.dp.toPx()
    drawRoundRect(Color.White, Offset(centerX - bar / 2, 0f), Size(bar, size.height), CornerRadius(bar / 2))
}

@Composable private fun CenteredFilmstrip(deck: FilmstripDeck, duration: Long, fraction: Float, dragging: Boolean,
                                          trackWidth: Dp, height: Dp) {
    // Smooth the player's 200 ms position samples. Dragging and seeks take effect immediately.
    val progress = remember(duration, dragging) { Animatable(fraction) }
    if (!dragging) LaunchedEffect(fraction, duration, progress) {
        if ((fraction - progress.value) * duration in 0f..1000f)
            progress.animateTo(fraction, tween(200, easing = LinearEasing))
        else progress.snapTo(fraction)
    }
    val outline = remember { Path() }
    Canvas(Modifier.fillMaxWidth().height(height).clipToBounds()) {
        centeredTrack(deck, duration, if (dragging) fraction else progress.value, trackWidth.toPx(), outline)
    }
}

@Composable internal fun FilmstripScrubber(
    sprite: Sprite?, position: Long, duration: Long, preview: Long?,
    update: (Long?) -> Unit, seek: (Long) -> Unit, mode: ScrubberMode = ScrubberMode.FULL_BAR,
    detailChunks: List<SpriteWindow> = emptyList()
) {
    if (duration <= 0) return
    val centered = mode == ScrubberMode.CENTERED_SCROLL
    val deck = remember(sprite, detailChunks) { FilmstripDeck(sprite, detailChunks) }
    val targetInterval = remember(deck, duration) { deck.targetTileIntervalMs(duration) }
    val current = preview ?: position
    val fraction = (current.toDouble() / duration).toFloat().coerceIn(0f, 1f)
    val height by animateDpAsState(if (preview == null) 34.dp else 50.dp, label = "strip")
    val haptics = LocalHapticFeedback.current
    val previewFrame = if (preview != null) deck.resolve(preview, duration) else null
    val index = previewFrame?.second
    val latestPosition by rememberUpdatedState(position)
    val latestInterval by rememberUpdatedState(targetInterval)
    val label = stringResource(R.string.scrub)
    val latestUpdate by rememberUpdatedState(update)
    val latestSeek by rememberUpdatedState(seek)
    BoxWithConstraints(Modifier.fillMaxWidth().height(60.dp).semantics {
        contentDescription = label
        stateDescription = stamp(current)
        progressBarRangeInfo = ProgressBarRangeInfo(fraction, 0f..1f)
        setProgress { seek((duration.toDouble() * it.coerceIn(0f, 1f)).roundToLong()); true }
    }.pointerInput(duration, mode) {
        awaitEachGesture {
            val down = awaitFirstDown()
            down.consume()
            val start = latestPosition
            val trackPx = centeredTrackWidthDp(duration, size.width / density, latestInterval) * density
            fun target(x: Float) = if (centered) centeredDragTargetMs(start, x - down.position.x, trackPx, duration)
                else (duration * (x.toDouble() / size.width).coerceIn(0.0, 1.0)).roundToLong()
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
        val trackWidth = centeredTrackWidthDp(duration, maxWidth.value, targetInterval).dp
        val crossing = if (centered && preview != null) (fraction * (trackWidth / tileWidth)).toInt() else index
        var previous by remember(mode) { mutableStateOf<Int?>(null) }
        LaunchedEffect(crossing) {
            if (crossing != null && previous != null && previous != crossing)
                haptics.performHapticFeedback(HapticFeedbackType.TextHandleMove)
            previous = crossing
        }
        if (centered) CenteredFilmstrip(deck, duration, fraction, preview != null, trackWidth, height)
        else FullFilmstrip(sprite, height, fraction, maxWidth)
        if (preview != null) {
            val card = minOf(maxWidth, 176.dp)
            val left = if (centered) (maxWidth - card) / 2 else
                (maxWidth * fraction - card / 2).coerceIn(0.dp, maxWidth - card)
            val shape = RoundedCornerShape(14.dp)
            Column(Modifier.align(Alignment.BottomStart).offset(x = left, y = (-66).dp)
                .width(card).wrapContentHeight(Alignment.Bottom, unbounded = true).height(if (previewFrame == null) 32.dp else 126.dp)
                .shadow(14.dp, shape).clip(shape).background(Color(0xff17171a))
                .border(1.dp, Color.White.copy(.75f), shape),
                horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.Center) {
                if (previewFrame != null) Canvas(Modifier.fillMaxWidth().weight(1f)) {
                    frame(previewFrame.first, previewFrame.second, 0, size.width.roundToInt(), true)
                }
                Text(stamp(preview) + " / " + stamp(duration), Modifier.padding(vertical = 6.dp),
                    fontFamily = FontFamily.Monospace, fontSize = 12.sp, color = Color.White, maxLines = 1)
            }
        }
    }
}

@Composable private fun FullFilmstrip(sprite: Sprite?, height: Dp, fraction: Float, maxWidth: Dp) {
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
}
