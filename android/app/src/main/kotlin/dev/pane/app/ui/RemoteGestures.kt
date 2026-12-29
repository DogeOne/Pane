package dev.pane.app.ui

import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.input.pointer.PointerInputScope
import androidx.compose.ui.unit.dp
import dev.pane.app.remote.RemoteInput
import dev.pane.app.remote.RemoteTouchMath
import dev.pane.app.remote.VideoPoint
import dev.pane.app.remote.VideoRect
import dev.pane.app.remote.VideoTransform
import kotlin.math.abs

/** Shared across input modes, scoped to the current desktop session. */
internal class DesktopPointer {
    var point by mutableStateOf(VideoPoint(.5f, .5f))
        private set

    fun position(event: RemoteInput): RemoteInput {
        return when (event) {
            is RemoteInput.Move -> event.also { point = it.point }
            is RemoteInput.Button -> event.copy(point = event.point ?: point).also { point = checkNotNull(it.point) }
            is RemoteInput.Wheel -> RemoteInput.Wheel(event.dy, event.dx, point)
            else -> event
        }
    }
}

/** Once a second finger lands, neither of the remaining ups may click or drag the desktop. */
internal suspend fun PointerInputScope.remoteGestures(
    fit: VideoRect, trackpad: Boolean, allowInput: Boolean,
    pointer: DesktopPointer, current: () -> VideoTransform, update: (VideoTransform) -> Unit,
    dispatch: (RemoteInput) -> Unit
) {
    fun send(event: RemoteInput) = dispatch(pointer.position(event))
    val slop = viewConfiguration.touchSlop
    val wheelStep = 32.dp.toPx()
    var lastTap: Offset? = null
    var lastTapTime = 0L
    awaitEachGesture {
        val first = awaitFirstDown()
        first.consume()
        val start = first.position
        val rect = RemoteTouchMath.videoRect(fit, current())
        val origin = RemoteTouchMath.normalized(rect, start.x, start.y)
        val doubleTap = trackpad && first.uptimeMillis - lastTapTime in 0..viewConfiguration.doubleTapTimeoutMillis &&
            lastTap?.let { (start - it).getDistance() < slop * 3 } == true
        lastTap = null
        var lastPoint: VideoPoint? = null
        var held = false
        var dragged = false
        var longPress = false
        var multi = false
        var center = Offset.Zero
        var initialGap = 0f
        var base = current()
        var transform = false
        var wheel = false
        var scrolled = 0
        var time = first.uptimeMillis
        var movedAt = time
        fun release() {
            if (held) send(RemoteInput.Button("left", "up", lastPoint))
            held = false
        }
        try {
            while (true) {
                val remaining = viewConfiguration.longPressTimeoutMillis - (time - first.uptimeMillis)
                val canHold = allowInput && !trackpad && origin != null && !dragged && !multi && !longPress
                val event = if (canHold) withTimeoutOrNull(remaining) { awaitPointerEvent() } else awaitPointerEvent()
                if (event == null) {
                    send(RemoteInput.Button("right", "click", origin))
                    longPress = true
                    continue
                }
                if (event.changes.any { it.isConsumed }) break
                val fingers = event.changes.filter { it.pressed }
                time = event.changes.first().uptimeMillis
                event.changes.forEach { it.consume() }
                if (fingers.isEmpty()) {
                    if (!allowInput || longPress || dragged) break
                    when {
                        multi && trackpad && !wheel && !transform &&
                            time - first.uptimeMillis < viewConfiguration.longPressTimeoutMillis ->
                            send(RemoteInput.Button("right", "click"))
                        multi -> Unit
                        trackpad -> {
                            send(RemoteInput.Button("left", "click"))
                            lastTap = start
                            lastTapTime = time
                        }
                        origin != null -> send(RemoteInput.Button("left", "click", origin))
                    }
                    break
                }

                if (fingers.size >= 2) {
                    release()
                    val a = fingers[0].position
                    val b = fingers[1].position
                    val centroid = (a + b) / 2f
                    val gap = (a - b).getDistance().coerceAtLeast(1f)
                    if (!multi) {
                        multi = true
                        center = centroid
                        initialGap = gap
                        base = current()
                        continue
                    }
                    val pan = centroid - center
                    // A pinch or diagonal stroke pans even vertically. A parallel vertical stroke scrolls.
                    if (!transform && !wheel) {
                        if (abs(gap - initialGap) > slop) transform = true
                        else if (pan.getDistance() > slop) {
                            wheel = allowInput && abs(pan.y) > abs(pan.x) * 1.4f
                            transform = !wheel
                        }
                    }
                    if (transform) {
                        update(RemoteTouchMath.transform(fit, base, gap / initialGap, pan.x, pan.y, center.x, center.y))
                    } else if (wheel) {
                        val steps = (pan.y / wheelStep).toInt()
                        if (steps != scrolled) send(RemoteInput.Wheel((scrolled - steps) * 120))
                        scrolled = steps
                    }
                    continue
                }
                if (multi || longPress || !allowInput) continue
                val finger = fingers.single()
                val pos = finger.position
                if (!dragged && (pos - start).getDistance() <= slop) continue
                val delta = pos - (if (dragged) finger.previousPosition else start)
                if (!dragged && (doubleTap || !trackpad && origin != null)) {
                    lastPoint = if (trackpad) null else origin
                    send(RemoteInput.Button("left", "down", lastPoint))
                    held = true
                }
                dragged = true
                if (trackpad) {
                    val point = RemoteTouchMath.trackpad(pointer.point, delta.x, delta.y, density,
                        time - movedAt, fit.width / fit.height)
                    movedAt = time
                    if (point != pointer.point) send(RemoteInput.Move(point))
                } else if (held) {
                    RemoteTouchMath.normalized(rect, pos.x, pos.y)?.let {
                        lastPoint = it
                        send(RemoteInput.Move(it))
                    }
                }
            }
        } finally {
            release()
        }
    }
}
