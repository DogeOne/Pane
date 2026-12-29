package dev.pane.app.ui

import androidx.core.graphics.createBitmap
import android.graphics.pdf.PdfRenderer
import android.os.ParcelFileDescriptor
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.gestures.rememberTransformableState
import androidx.compose.foundation.gestures.transformable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.pager.PagerState
import androidx.compose.foundation.pager.VerticalPager
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.unit.IntSize
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import kotlinx.coroutines.*
import java.io.File
import kotlin.math.*

private const val PDF_LIMIT = 64L shl 20

// Each render owns its descriptor. Closing the screen can unlink the file while native rendering finishes.
private suspend fun <T> File.pdf(read: (PdfRenderer) -> T): T? = withContext(Dispatchers.IO) {
    try {
        ParcelFileDescriptor.open(this@pdf, ParcelFileDescriptor.MODE_READ_ONLY).use { descriptor ->
            PdfRenderer(descriptor).use(read)
        }
    } catch (_: Exception) { null }
}

internal data class PdfSource(val file: File?, val pager: PagerState, val failed: Boolean)

@Composable internal fun rememberPdfSource(
    vm: LanViewModel, item: Selection, pageCount: suspend (File) -> Int? = { file -> file.pdf { it.pageCount } }
): PdfSource {
    val generation = vm.previewGeneration
    var file by remember(item, generation) { mutableStateOf<File?>(null) }
    var pages by remember { mutableIntStateOf(0) }
    var failed by remember(item, generation) { mutableStateOf(false) }
    // Keep the pager and its last page count alive while the private copy is being replaced.
    val pager = rememberPagerState { pages }
    LaunchedEffect(item, generation) {
        val staged = vm.temporary.stage(vm, item)
        val count = staged?.let { pageCount(it) } ?: 0
        if (count <= 0) {
            withContext(Dispatchers.IO) { staged?.delete() }
            failed = true
        } else {
            pages = count
            file = staged
        }
    }
    return PdfSource(file, pager, failed)
}

@Composable internal fun PdfViewer(vm: LanViewModel, item: Selection) {
    if (item.entry.version.size > PDF_LIMIT) return ReaderStatus(true, R.string.pdf_too_large)
    val (file, pager, failed) = rememberPdfSource(vm, item)
    val source = file ?: return ReaderStatus(failed)
    val pages = pager.pageCount
    val scope = rememberCoroutineScope()
    Box(Modifier.fillMaxSize().background(Color(0xffdce5e4))) {
        VerticalPager(pager, Modifier.fillMaxSize().padding(bottom = 56.dp), pageSpacing = 8.dp) {
            PdfPage(source, it)
        }
        Surface(Modifier.align(Alignment.BottomCenter).fillMaxWidth()) {
            Row(horizontalArrangement = Arrangement.Center, verticalAlignment = Alignment.CenterVertically) {
                val page = pager.currentPage
                GlyphButton(Glyph.Previous, R.string.page_previous, enabled = page > 0) {
                    scope.launch { pager.animateScrollToPage(page - 1) }
                }
                Text("${page + 1} / $pages", style = MaterialTheme.typography.titleMedium)
                GlyphButton(Glyph.Next, R.string.page_next, enabled = page + 1 < pages) {
                    scope.launch { pager.animateScrollToPage(page + 1) }
                }
            }
        }
    }
}

@Composable private fun PdfPage(file: File, pageIndex: Int) {
    var picture by remember(file, pageIndex) { mutableStateOf<ImageBitmap?>(null) }
    var failed by remember(file, pageIndex) { mutableStateOf(false) }
    var viewport by remember { mutableStateOf(IntSize.Zero) }
    var zoom by remember { mutableFloatStateOf(1f) }
    var pan by remember { mutableStateOf(Offset.Zero) }
    val transform = rememberTransformableState { factor, delta, _ ->
        zoom = (zoom * factor).coerceIn(1f, 5f)
        val x = viewport.width * (zoom - 1) / 2
        val y = viewport.height * (zoom - 1) / 2
        pan = Offset((pan.x + delta.x).coerceIn(-x, x), (pan.y + delta.y).coerceIn(-y, y))
    }
    LaunchedEffect(file, pageIndex, viewport) {
        if (viewport == IntSize.Zero) return@LaunchedEffect
        picture = file.pdf { pdf ->
            pdf.openPage(pageIndex).use { page ->
                val w = page.width.toDouble()
                val h = page.height.toDouble()
                require(w > 0 && h > 0)
                val scale = minOf(2 * min(viewport.width / w, viewport.height / h),
                    sqrt(3_000_000 / (w * h)), 4096 / max(w, h))
                createBitmap(max(1, (w * scale).roundToInt()), max(1, (h * scale).roundToInt())).apply {
                    eraseColor(android.graphics.Color.WHITE)
                    page.render(this, null, null, PdfRenderer.Page.RENDER_MODE_FOR_DISPLAY)
                }.asImageBitmap()
            }
        }
        failed = picture == null
    }
    Box(Modifier.fillMaxSize().clipToBounds().onSizeChanged { viewport = it }
        .transformable(transform, canPan = { zoom > 1f }), contentAlignment = Alignment.Center) {
        val bitmap = picture
        if (bitmap == null) ReaderStatus(failed)
        else Image(bitmap, null, Modifier.fillMaxSize().graphicsLayer {
            scaleX = zoom
            scaleY = zoom
            translationX = pan.x
            translationY = pan.y
        })
    }
}
