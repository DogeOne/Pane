package dev.pane.app.remote

import kotlin.math.hypot
import kotlin.math.min
import kotlin.math.roundToInt

data class VideoRect(val left: Float, val top: Float, val width: Float, val height: Float)
data class VideoTransform(val scale: Float = 1f, val offsetX: Float = 0f, val offsetY: Float = 0f)
data class VideoPoint(val x: Float, val y: Float) {
    init { require(x in 0f..1f && y in 0f..1f) }
}

object RemoteTouchMath {
    fun fitRect(viewportW: Int, viewportH: Int, videoW: Int, videoH: Int): VideoRect {
        require(viewportW > 0 && viewportH > 0 && videoW > 0 && videoH > 0)
        val ratio = min(viewportW.toFloat() / videoW, viewportH.toFloat() / videoH)
        val w = videoW * ratio
        val h = videoH * ratio
        return VideoRect((viewportW - w) / 2, (viewportH - h) / 2, w, h)
    }

    // Keep the point under the previous pinch centroid anchored as the fingers move.
    fun transform(fit: VideoRect, current: VideoTransform, zoom: Float, panX: Float, panY: Float,
                  focusX: Float = fit.left + fit.width / 2, focusY: Float = fit.top + fit.height / 2): VideoTransform {
        val scale = (current.scale * zoom).coerceIn(1f, 3f)
        val ratio = scale / current.scale
        fun axis(edge: Float, size: Float, offset: Float, focus: Float, pan: Float): Float {
            val limit = (size * (scale - 1) / 2 - edge).coerceAtLeast(0f)
            val anchored = offset * ratio + (focus - edge - size / 2) * (1 - ratio)
            return (anchored + pan).coerceIn(-limit, limit)
        }
        return VideoTransform(scale, axis(fit.left, fit.width, current.offsetX, focusX, panX),
            axis(fit.top, fit.height, current.offsetY, focusY, panY))
    }

    fun videoRect(fit: VideoRect, transform: VideoTransform): VideoRect = with(transform) {
        VideoRect(fit.left + offsetX - fit.width * (scale - 1) / 2,
            fit.top + offsetY - fit.height * (scale - 1) / 2, fit.width * scale, fit.height * scale)
    }

    fun normalized(rect: VideoRect, touchX: Float, touchY: Float): VideoPoint? {
        val x = (touchX - rect.left) / rect.width
        val y = (touchY - rect.top) / rect.height
        return if (x in 0f..1f && y in 0f..1f) VideoPoint(x, y) else null
    }

    // Speeds in dp/ms give the same gain for an equal stroke sampled at 60 or 120 Hz.
    fun trackpad(point: VideoPoint, dx: Float, dy: Float, density: Float, dtMs: Long, aspect: Float): VideoPoint {
        require(density > 0 && aspect > 0)
        val speed = hypot(dx, dy) / density / dtMs.coerceIn(4L, 50L)
        val gain = (0.65f + 1.85f * speed / (speed + 0.7f)) / (density * 420f)
        return VideoPoint((point.x + dx * gain * min(1f, 1f / aspect)).coerceIn(0f, 1f),
            (point.y + dy * gain * min(1f, aspect)).coerceIn(0f, 1f))
    }

    // Follow the pointer while zoomed so the aim point stays inside the viewport.
    fun follow(fit: VideoRect, current: VideoTransform, point: VideoPoint): VideoTransform {
        val rect = videoRect(fit, current)
        val x = rect.left + point.x * rect.width
        val y = rect.top + point.y * rect.height
        return transform(fit, current, 1f, x.coerceIn(0f, fit.width + 2 * fit.left) - x,
            y.coerceIn(0f, fit.height + 2 * fit.top) - y)
    }

    fun relative(dragDx: Float, dragDy: Float, sensitivity: Float = 1f): RemoteInput.Relative {
        val distance = hypot(dragDx, dragDy)
        val gain = sensitivity * (0.75f + 1.75f * (distance / (distance + 16f)))
        fun delta(value: Float) = (value * gain).coerceIn(-512f, 512f).roundToInt()
        return RemoteInput.Relative(delta(dragDx), delta(dragDy))
    }
}
