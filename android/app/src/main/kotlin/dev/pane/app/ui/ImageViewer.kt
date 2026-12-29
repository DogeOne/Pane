package dev.pane.app.ui

import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.snap
import androidx.compose.animation.core.spring
import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.gestures.calculateCentroid
import androidx.compose.foundation.gestures.calculatePan
import androidx.compose.foundation.gestures.calculateZoom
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
import dev.pane.app.api.Page
import kotlinx.coroutines.launch
import kotlin.math.abs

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
    ImageGallery(vm.state, vm::loadImage, vm::imagePage, vm::back, vm.previewGeneration,
        save = vm::savePhoto, share = { vm.sharePhoto(activity, it) }, cancel = vm::cancelTransfer)
}

// Capture the visible entry, including entries from pages owned only by the gallery.
// Nothing asynchronous reads the pager index after the tap.
internal fun LanState.photoSelection(image: Entry): Selection? {
    val folder = share ?: return null
    if (screen != Screen.IMAGE || !available || !folder.preview || !folder.stat || !folder.download ||
        !image.isImage || cursorStale) return null
    return Selection(image, directory.child(image.name))
}

@Composable internal fun ImageGallery(
    folder: LanState, load: suspend (Entry) -> ImageBitmap?, pageAt: suspend (String) -> Page?, back: () -> Unit,
    previewGeneration: Long = 0, save: (Selection) -> Unit = {}, share: (Selection) -> Unit = {},
    cancel: () -> Unit = {}
) {
    val images = remember { folder.entries.filter { it.isImage }.toMutableStateList() }
    var index by remember { mutableIntStateOf(images.indexOf(folder.image).coerceAtLeast(0)) }
    var cursor by remember { mutableStateOf(folder.nextCursor) }
    var loadingMore by remember { mutableStateOf(false) }
    var pageError by remember { mutableStateOf(false) }
    var show by remember { mutableStateOf(true) }
    val scope = rememberCoroutineScope()
    val image = images[index]

    fun move(direction: Int) {
        if (loadingMore) return
        pageError = false
        if (direction < 0) {
            if (index > 0) index--
            return
        }
        if (index < images.lastIndex) { index++; return }
        if (cursor == null) return
        loadingMore = true
        // Follow the sorted cursor without mutating the browser's saved pages or scroll anchor.
        scope.launch {
            val seen = mutableSetOf<String>()
            try {
                while (index == images.lastIndex) {
                    val token = cursor ?: break
                    val page = if (seen.add(token)) pageAt(token) else null
                    if (page == null) { pageError = true; show = true; break }
                    images.addAll(page.entries.filter { it.isImage })
                    cursor = page.nextCursor
                }
                if (index < images.lastIndex) index++
            } finally { loadingMore = false }
        }
    }

    CompositionLocalProvider(LocalContentColor provides Color.White) {
        Box(Modifier.fillMaxSize().background(Color.Black), contentAlignment = Alignment.Center) {
            key(image, previewGeneration) { ZoomableImage(image, load, ::move) { show = !show } }
            if (!show && loadingMore) CircularProgressIndicator(color = Color.White)
            if (show) {
                Row(Modifier.align(Alignment.TopCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(listOf(Color.Black.copy(.78f), Color.Transparent)))
                    .safeDrawingPadding().padding(8.dp, 10.dp, 16.dp, 24.dp), verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.close, click = back)
                    Text(image.name, Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis)
                    val enabled = folder.photoSelection(image) != null && !folder.busy && folder.transfer == null
                    TextButton({ folder.photoSelection(images[index])?.let(save) }, enabled = enabled,
                        colors = ButtonDefaults.textButtonColors(contentColor = Color.White, disabledContentColor = Color.Gray)) {
                        Text(stringResource(R.string.photo_save))
                    }
                    TextButton({ folder.photoSelection(images[index])?.let(share) }, enabled = enabled,
                        colors = ButtonDefaults.textButtonColors(contentColor = Color.White, disabledContentColor = Color.Gray)) {
                        Text(stringResource(R.string.photo_share))
                    }
                }
                Column(Modifier.align(Alignment.BottomCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(listOf(Color.Transparent, Color.Black.copy(.82f))))
                    .safeDrawingPadding().padding(vertical = 18.dp), horizontalAlignment = Alignment.CenterHorizontally) {
                    folder.transfer?.let { TransferBanner(it, cancel) }
                    if (folder.busy && folder.transfer == null) LinearProgressIndicator()
                    folder.message?.let {
                        Text(it.resolve(androidx.compose.ui.platform.LocalContext.current), Modifier.padding(12.dp))
                    }
                    if (pageError) Text(stringResource(R.string.image_more_error))
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        GlyphButton(Glyph.Previous, R.string.image_previous, enabled = index > 0 && !loadingMore) { move(-1) }
                        Box(Modifier.widthIn(min = 96.dp), contentAlignment = Alignment.Center) {
                            if (loadingMore) CircularProgressIndicator(Modifier.size(22.dp), color = Color.White)
                            else Text("${index + 1} / ${images.size}" + if (cursor != null) "+" else "")
                        }
                        GlyphButton(Glyph.Next, R.string.image_next,
                            enabled = !loadingMore && (index < images.lastIndex || cursor != null)) { move(1) }
                    }
                }
            }
        }
    }
}

@Composable private fun ZoomableImage(
    entry: Entry, load: suspend (Entry) -> ImageBitmap?, move: (Int) -> Unit, toggle: () -> Unit
) {
    val navigate by rememberUpdatedState(move)
    var drag by remember { mutableStateOf<Float?>(null) }
    val translation by animateFloatAsState(drag ?: 0f, if (drag == null) spring() else snap(), label = "photo")
    var scale by remember { mutableFloatStateOf(1f) }
    var offset by remember { mutableStateOf(Offset.Zero) }
    var bitmap by remember { mutableStateOf<ImageBitmap?>(null) }
    var error by remember { mutableIntStateOf(0) }
    LaunchedEffect(entry) {
        if (entry.version.size > MAX_IMAGE_BYTES) error = R.string.image_limit
        else {
            bitmap = load(entry)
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
        // A pinch owns the rest of its gesture, even after one finger lifts or zoom reaches fit.
        awaitEachGesture {
            val down = awaitFirstDown(requireUnconsumed = false)
            var paging = scale <= 1.01f
            var moving = false
            val threshold = minOf(64.dp.toPx(), size.width * .22f)
            try {
                while (true) {
                    val event = awaitPointerEvent()
                    if (event.changes.any { it.isConsumed }) break
                    if (event.changes.size > 1) {
                        paging = false
                        drag = null
                        moving = true
                    }
                    val finger = event.changes.first()
                    val delta = finger.position - down.position
                    if (!moving && delta.getDistance() > viewConfiguration.touchSlop) moving = true
                    if (event.changes.none { it.pressed }) {
                        if (moving && paging && abs(delta.x) >= threshold && abs(delta.x) > abs(delta.y) * 1.3f) {
                            finger.consume()
                            navigate(if (delta.x < 0) 1 else -1)
                        }
                        break
                    }
                    if (!moving) continue
                    if (paging) {
                        drag = if (abs(delta.x) > abs(delta.y)) delta.x else 0f
                    } else {
                        adjust(event.calculateCentroid(useCurrent = false), event.calculatePan(), event.calculateZoom(),
                            size.width, size.height)
                    }
                    event.changes.forEach { it.consume() }
                }
            } finally { drag = null }
        }
    }, contentAlignment = Alignment.Center) {
        val photo = bitmap
        when {
            error != 0 -> Text(stringResource(error), Modifier.padding(28.dp))
            photo == null -> CircularProgressIndicator(color = Color.White)
            else -> Image(photo, entry.name, Modifier.fillMaxSize().graphicsLayer {
                scaleX = scale
                scaleY = scale
                translationX = offset.x + translation
                translationY = offset.y
            })
        }
    }
}
