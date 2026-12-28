package dev.pane.app.ui

import android.graphics.Typeface
import androidx.compose.foundation.Canvas
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.*
import androidx.compose.ui.graphics.*
import androidx.compose.ui.graphics.drawscope.*
import dev.pane.app.api.Entry

internal enum class FileKind(val accent: Color) {
    FOLDER(Color(0xffdf9319)), APK(Color(0xff129861)), TEXT(Color(0xff168ad0)),
    CODE(Color(0xff5256ac)), PDF(Color(0xffdc3844)), WORD(Color(0xff2262c9)),
    EXCEL(Color(0xff128553)), SLIDES(Color(0xffdf5826)), ARCHIVE(Color(0xffcf8416)),
    AUDIO(Color(0xff7149c5)), APP(Color(0xff516b85)), VIDEO(Color(0xff8050bc)),
    PHOTO(Color(0xff008e89)), FILE(Color(0xff637a91));

    val thumbnail get() = this == PHOTO || this == VIDEO || this == APK
    val opensDirectly get() = this != FILE && this != APP && this != ARCHIVE
}

internal val Entry.kind: FileKind get() = when {
    directory -> FileKind.FOLDER
    isImage -> FileKind.PHOTO
    isVideo -> FileKind.VIDEO
    else -> when (extension) {
        "apk" -> FileKind.APK
        "txt", "md", "markdown", "log", "ini", "cfg", "conf" -> FileKind.TEXT
        "json", "xml", "yaml", "yml", "kt", "java", "go", "py", "js", "ts", "html", "css",
        "c", "cpp", "rs", "sh", "ps1", "sql", "csv" -> FileKind.CODE
        "pdf" -> FileKind.PDF
        "doc", "docx" -> FileKind.WORD
        "xls", "xlsx" -> FileKind.EXCEL
        "ppt", "pptx" -> FileKind.SLIDES
        "zip", "rar", "7z", "tar", "gz", "bz2", "xz" -> FileKind.ARCHIVE
        "mp3", "flac", "wav", "m4a", "aac", "ogg", "opus" -> FileKind.AUDIO
        "exe", "msi", "iso", "dmg" -> FileKind.APP
        else -> FileKind.FILE
    }
}

@Composable internal fun FileTypeIcon(kind: FileKind, modifier: Modifier) {
    Canvas(modifier) {
        val factor = size.minDimension / 48
        translate((size.width - size.minDimension) / 2, (size.height - size.minDimension) / 2) {
            scale(factor, factor, Offset.Zero) { drawFile(kind) }
        }
    }
}

private fun DrawScope.drawFile(kind: FileKind) {
    val ink = kind.accent
    val light = lerp(ink, Color.White, .48f)
    val paper = lerp(ink, Color.White, .78f)
    val dark = lerp(ink, Color.Black, .26f)
    fun box(x: Int, y: Int, w: Int, h: Int, color: Color, radius: Float = 3f) =
        drawRoundRect(color, Offset(x.toFloat(), y.toFloat()), Size(w.toFloat(), h.toFloat()), CornerRadius(radius))
    fun dot(x: Int, y: Int, radius: Float, color: Color) =
        drawCircle(color, radius, Offset(x.toFloat(), y.toFloat()))
    fun line(x: Int, y: Int, end: Int, bottom: Int, color: Color, width: Float = 2.5f) =
        drawLine(color, Offset(x.toFloat(), y.toFloat()), Offset(end.toFloat(), bottom.toFloat()), width, StrokeCap.Round)
    fun triangle(x: Float, y: Float, b: Float, c: Float, d: Float, e: Float, color: Color) =
        drawPath(Path().apply { moveTo(x, y); lineTo(b, c); lineTo(d, e); close() }, color)

    when (kind) {
        FileKind.FOLDER -> {
            box(3, 8, 19, 14, ink, 4f)
            box(3, 12, 42, 28, ink, 5f)
            box(6, 15, 36, 18, Color(0xfffff3c5))
            box(3, 19, 42, 21, Color(0xffffc54e), 5f)
            line(10, 33, 20, 33, Color(0xffffe89a))
        }
        FileKind.APK -> {
            line(15, 14, 11, 7, dark)
            line(33, 14, 37, 7, dark)
            drawArc(ink, 180f, 180f, true, Offset(8f, 10f), Size(32f, 26f))
            dot(17, 18, 1.8f, Color.White)
            dot(31, 18, 1.8f, Color.White)
            box(9, 25, 30, 14, Color(0xff36c887))
            for (x in listOf(3, 41)) box(x, 25, 4, 11, ink)
            for (x in listOf(15, 28)) box(x, 35, 5, 9, ink)
        }
        FileKind.AUDIO -> {
            dot(23, 25, 20f, dark)
            dot(23, 25, 16f, ink)
            dot(23, 25, 12f, dark)
            dot(23, 25, 6f, Color(0xff4cd3c1))
            dot(23, 25, 2f, Color.White)
            line(35, 10, 35, 31, Color.White, 3f)
            line(35, 10, 42, 14, Color.White, 4f)
            dot(31, 32, 5f, Color.White)
        }
        FileKind.VIDEO -> {
            box(3, 8, 42, 32, dark, 6f)
            box(3, 15, 42, 19, ink)
            for (x in 8..38 step 7) box(x, 11, 4, 2, light)
            triangle(20f, 17f, 20f, 32f, 32f, 24.5f, Color.White)
        }
        FileKind.PHOTO -> {
            box(3, 7, 42, 34, ink, 6f)
            box(6, 10, 36, 28, Color(0xffbdf0ef))
            dot(33, 17, 4f, Color(0xffffba38))
            triangle(7f, 38f, 19f, 18f, 34f, 38f, ink)
            triangle(19f, 38f, 33f, 24f, 42f, 38f, dark)
        }
        FileKind.APP -> {
            box(4, 6, 36, 31, dark, 5f)
            box(7, 15, 30, 19, light)
            for (x in 10..18 step 4) dot(x, 11, 1.25f, paper)
            dot(32, 31, 13f, ink)
            dot(32, 31, 10f, paper)
            dot(32, 31, 4f, dark)
            dot(32, 31, 2f, Color.White)
        }
        else -> {
            box(9, 4, 30, 40, light, 4f)
            box(9, 4, 30, 38, paper, 4f)
            triangle(28f, 4f, 39f, 4f, 39f, 15f, light)
            triangle(28f, 4f, 28f, 15f, 39f, 15f, ink)
            when (kind) {
                FileKind.ARCHIVE -> {
                    for (i in 0..6) box(18 + 4 * (i % 2), 4 + i * 3, 5, 3, ink, .5f)
                    box(16, 25, 13, 13, dark)
                    box(19, 31, 7, 4, Color(0xffffcc62))
                }
                FileKind.CODE -> {
                    for (x in listOf(19, 31)) {
                        val tip = if (x == 19) 13 else 37
                        line(x, 22, tip, 28, dark)
                        line(x, 34, tip, 28, dark)
                    }
                    line(27, 19, 22, 36, ink)
                }
                FileKind.TEXT, FileKind.FILE -> {
                    if (kind == FileKind.TEXT) {
                        box(8, 4, 5, 40, ink)
                        for (y in 12..38 step 8) line(6, y, 11, y, dark)
                    }
                    for (y in 21..33 step 6) line(17, y, if (y == 33) 27 else 33, y, ink)
                }
                else -> {
                    for (y in 20..35 step 5) line(19, y, 34, y, light)
                    if (kind == FileKind.EXCEL) for (x in 23..33 step 5) line(x, 20, x, 35, light, 1f)
                    val label = when (kind) {
                        FileKind.WORD -> "W"
                        FileKind.EXCEL -> "X"
                        FileKind.SLIDES -> "P"
                        else -> "PDF"
                    }
                    val width = if (label.length == 1) 23 else 34
                    box(3, 19, width, 22, dark, 4f)
                    box(3, 18, width, 21, ink, 4f)
                    drawContext.canvas.nativeCanvas.drawText(label, 3f + width / 2f, 34f,
                        android.graphics.Paint(android.graphics.Paint.ANTI_ALIAS_FLAG).apply {
                            color = android.graphics.Color.WHITE
                            typeface = Typeface.DEFAULT_BOLD
                            textSize = if (label.length == 1) 16f else 13f
                            textAlign = android.graphics.Paint.Align.CENTER
                        })
                }
            }
        }
    }
}
