package dev.pane.app.ui

import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.layout.*
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.*
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.api.Entry
import kotlinx.coroutines.launch

@Composable internal fun Immersive(activity: MainActivity, enabled: Boolean = true) {
    DisposableEffect(activity, enabled) {
        val window = activity.window
        val bars = WindowCompat.getInsetsController(window, window.decorView)
        val behavior = bars.systemBarsBehavior
        if (enabled) {
            bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            bars.hide(WindowInsetsCompat.Type.systemBars())
        }
        onDispose {
            bars.show(WindowInsetsCompat.Type.systemBars())
            bars.systemBarsBehavior = behavior
        }
    }
}

@Composable internal fun ImageViewer(activity: MainActivity, vm: LanViewModel) {
    Immersive(activity)
    val folder = vm.state
    val images = remember { folder.entries.filter { it.isImage }.toMutableStateList() }
    var index by remember { mutableIntStateOf(images.indexOf(folder.image).coerceAtLeast(0)) }
    var cursor by remember { mutableStateOf(folder.nextCursor) }
    var loadingMore by remember { mutableStateOf(false) }
    var pageError by remember { mutableStateOf(false) }
    var show by remember { mutableStateOf(true) }
    val scope = rememberCoroutineScope()
    val image = images[index]

    fun next() {
        if (index < images.lastIndex) { index++; return }
        // Follow the sorted cursor without mutating the browser's saved pages or scroll anchor.
        scope.launch {
            loadingMore = true
            pageError = false
            val seen = mutableSetOf<String>()
            try {
                while (index == images.lastIndex) {
                    val token = cursor ?: break
                    val page = if (seen.add(token)) vm.imagePage(token) else null
                    if (page == null) { pageError = true; break }
                    images.addAll(page.entries.filter { it.isImage })
                    cursor = page.nextCursor
                }
                if (index < images.lastIndex) index++
            } finally { loadingMore = false }
        }
    }

    CompositionLocalProvider(LocalContentColor provides Color.White) {
        Box(Modifier.fillMaxSize().background(Color.Black), contentAlignment = Alignment.Center) {
            key(image) { ZoomableImage(vm, image) { show = !show } }
            if (show) {
                Row(Modifier.align(Alignment.TopCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(listOf(Color.Black.copy(.78f), Color.Transparent)))
                    .safeDrawingPadding().padding(8.dp, 10.dp, 16.dp, 24.dp), verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.close, click = vm::back)
                    Text(image.name, Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis)
                }
                Column(Modifier.align(Alignment.BottomCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(listOf(Color.Transparent, Color.Black.copy(.82f))))
                    .safeDrawingPadding().padding(vertical = 18.dp), horizontalAlignment = Alignment.CenterHorizontally) {
                    if (pageError) Text(stringResource(R.string.image_more_error))
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        GlyphButton(Glyph.Previous, R.string.image_previous, enabled = index > 0 && !loadingMore) { index-- }
                        Box(Modifier.widthIn(min = 96.dp), contentAlignment = Alignment.Center) {
                            if (loadingMore) CircularProgressIndicator(Modifier.size(22.dp), color = Color.White)
                            else Text("${index + 1} / ${images.size}" + if (cursor != null) "+" else "")
                        }
                        GlyphButton(Glyph.Next, R.string.image_next,
                            enabled = !loadingMore && (index < images.lastIndex || cursor != null), click = ::next)
                    }
                }
            }
        }
    }
}

@Composable private fun ZoomableImage(vm: LanViewModel, entry: Entry, toggle: () -> Unit) {
    var scale by remember { mutableFloatStateOf(1f) }
    var offset by remember { mutableStateOf(Offset.Zero) }
    var bitmap by remember { mutableStateOf<ImageBitmap?>(null) }
    var error by remember { mutableIntStateOf(0) }
    LaunchedEffect(entry) {
        if (entry.version.size > MAX_IMAGE_BYTES) error = R.string.image_limit
        else {
            bitmap = vm.loadImage(entry)
            if (bitmap == null) error = R.string.image_error
        }
    }
    fun adjust(focus: Offset, delta: Offset, zoom: Float, width: Int, height: Int) {
        val original = bitmap ?: return
        val next = (scale * zoom).coerceIn(1f, 6f)
        val center = Offset(width / 2f, height / 2f)
        val point = focus - center
        val shift = point + (offset - point) * (next / scale) + delta
        val fit = minOf(width.toFloat() / original.width, height.toFloat() / original.height)
        val maxX = ((original.width * fit * next - width) / 2f).coerceAtLeast(0f)
        val maxY = ((original.height * fit * next - height) / 2f).coerceAtLeast(0f)
        offset = Offset(shift.x.coerceIn(-maxX, maxX), shift.y.coerceIn(-maxY, maxY))
        scale = next
    }
    Box(Modifier.fillMaxSize().pointerInput(Unit) {
        detectTapGestures(onTap = { toggle() }, onDoubleTap = {
            adjust(it, Offset.Zero, if (scale > 1f) 1f / scale else 2.5f, size.width, size.height)
        })
    }.pointerInput(Unit) {
        detectTransformGestures { focus, delta, zoom, _ -> adjust(focus, delta, zoom, size.width, size.height) }
    }, contentAlignment = Alignment.Center) {
        val photo = bitmap
        when {
            error != 0 -> Text(stringResource(error), Modifier.padding(28.dp))
            photo == null -> CircularProgressIndicator(color = Color.White)
            else -> Image(photo, entry.name, Modifier.fillMaxSize().graphicsLayer {
                scaleX = scale
                scaleY = scale
                translationX = offset.x
                translationY = offset.y
            })
        }
    }
}
