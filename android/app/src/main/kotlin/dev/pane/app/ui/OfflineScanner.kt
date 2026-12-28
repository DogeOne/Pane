package dev.pane.app.ui

import androidx.camera.core.ImageProxy
import androidx.camera.view.CameraController
import androidx.camera.view.LifecycleCameraController
import androidx.camera.view.PreviewView
import androidx.compose.foundation.layout.*
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.lifecycle.LifecycleOwner
import com.google.zxing.*
import com.google.zxing.common.HybridBinarizer
import com.google.zxing.qrcode.QRCodeReader
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

/** Read only the luma plane. Padding at the end of a row is not part of the image. */
private fun decodeFrame(image: ImageProxy): String? {
    val plane = image.planes.first()
    val width = image.width
    val height = image.height
    val bytes = ByteArray(width * height)
    val raw = plane.buffer.duplicate()
    if (plane.pixelStride != 1) return null
    for (y in 0 until height) {
        raw.position(y * plane.rowStride)
        raw.get(bytes, y * width, width)
    }
    return decodeQr(bytes, width, height)
}

internal fun decodeQr(bytes: ByteArray, width: Int, height: Int): String? {
    val source = PlanarYUVLuminanceSource(bytes, width, height, 0, 0, width, height, false)
    return try {
        QRCodeReader().decode(BinaryBitmap(HybridBinarizer(source))).text
    } catch (_: ReaderException) { null }
}

@Composable internal fun OfflineScanner(owner: LifecycleOwner, onResult: (String?) -> Unit) {
    val context = LocalContext.current
    val preview = remember { PreviewView(context) }
    val callback by rememberUpdatedState(onResult)
    AndroidView({ preview }, modifier = Modifier.fillMaxWidth().height(260.dp))
    DisposableEffect(owner) {
        val executor = Executors.newSingleThreadExecutor()
        val active = AtomicBoolean(true)
        val camera = LifecycleCameraController(context)
        fun deliver(result: String?) = context.mainExecutor.execute {
            if (active.compareAndSet(true, false)) callback(result)
        }
        try {
            camera.setEnabledUseCases(CameraController.IMAGE_ANALYSIS)
            camera.setImageAnalysisAnalyzer(executor) { image ->
                try {
                    if (active.get()) decodeFrame(image)?.let(::deliver)
                } finally { image.close() }
            }
            preview.controller = camera
            camera.bindToLifecycle(owner)
            val init = camera.initializationFuture
            init.addListener({ if (runCatching { init.get() }.isFailure) deliver(null) }, context.mainExecutor)
        } catch (_: RuntimeException) { deliver(null) }
        onDispose {
            active.set(false)
            camera.clearImageAnalysisAnalyzer()
            camera.unbind()
            preview.controller = null
            executor.shutdown()
        }
    }
}
