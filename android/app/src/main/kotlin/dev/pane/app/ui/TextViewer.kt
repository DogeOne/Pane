package dev.pane.app.ui

import androidx.compose.foundation.*
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.*
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.pane.app.R
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import java.nio.ByteBuffer
import java.nio.CharBuffer
import java.nio.charset.Charset
import java.nio.charset.CodingErrorAction

internal const val TEXT_LIMIT = 4 shl 20

internal object CharsetDetector {
    fun decode(data: ByteArray, truncated: Boolean): String {
        require(data.size <= TEXT_LIMIT)
        val input = ByteBuffer.wrap(data)
        val chars = CharBuffer.allocate(data.size)
        fun decodeWith(charset: Charset, strict: Boolean): String? {
            input.rewind()
            chars.clear()
            val decoder = charset.newDecoder()
            if (!strict) decoder.onMalformedInput(CodingErrorAction.REPLACE).onUnmappableCharacter(CodingErrorAction.REPLACE)
            // At a preview boundary leave any incomplete trailing sequence in the input.
            if (decoder.decode(input, chars, !truncated).isError) return null
            chars.flip()
            if (chars.hasRemaining() && chars[0] == '\uFEFF') chars.position(1)
            return chars.toString()
        }
        if (data.size >= 2 && (input.getShort(0).toInt() and 0xffff) in listOf(0xfeff, 0xfffe))
            return checkNotNull(decodeWith(Charsets.UTF_16, false))
        return decodeWith(Charsets.UTF_8, true) ?: checkNotNull(decodeWith(Charset.forName("GB18030"), false))
    }
}

internal data class TextBlock(val start: Int, val end: Int, val inFence: Boolean)

internal class TextPreview(data: ByteArray, size: Long) {
    val truncated = size > TEXT_LIMIT
    val content = CharsetDetector.decode(data, truncated)
    // Bound Compose paragraph layout even for minified files or millions of empty lines.
    val blocks = buildList {
        var start = 0
        var fence = false
        var initial = false
        var lines = 0
        for (i in content.indices) {
            if ((i == 0 || content[i - 1] == '\n') && content.startsWith("```", i)) fence = !fence
            val newline = content[i] == '\n'
            if (newline) lines++
            if (i == content.lastIndex || (newline && (lines >= 48 || i - start >= 1024)) ||
                (i - start >= 2047 && !content[i].isHighSurrogate())) {
                add(TextBlock(start, if (newline) i else i + 1, initial))
                start = i + 1
                initial = fence
                lines = 0
            }
        }
    }
}

private val heading = Regex("^(#{1,6}) +(.+)$")
private val bold = Regex("\\*\\*(.+?)\\*\\*")
internal fun markdown(text: String, inFence: Boolean, size: Int) = buildAnnotatedString {
    var code = inFence
    var first = true
    for (line in text.lineSequence()) {
        if (line.startsWith("```")) { code = !code; continue }
        if (!first) append('\n')
        first = false
        if (code) {
            withStyle(SpanStyle(fontFamily = FontFamily.Monospace, background = Color(0xffe1ece9))) {
                append(line)
            }
            continue
        }
        val match = heading.matchEntire(line)
        val body = match?.groupValues?.get(2) ?: if (line.take(2) in listOf("- ", "* ", "+ "))
            "•  " + line.drop(2) else line
        if (match != null) pushStyle(SpanStyle(fontWeight = FontWeight.Bold,
            fontSize = (size + 9 - match.groupValues[1].length).sp, color = Color(0xff006b59)))
        var from = 0
        for (em in bold.findAll(body)) {
            append(body.substring(from, em.range.first))
            withStyle(SpanStyle(fontWeight = FontWeight.Bold)) { append(em.groupValues[1]) }
            from = em.range.last + 1
        }
        append(body.substring(from))
        if (match != null) pop()
    }
}

@Composable internal fun TextViewer(vm: LanViewModel, item: Selection) {
    val context = LocalContext.current
    var preview by remember(item, vm.previewGeneration) { mutableStateOf<TextPreview?>(null) }
    var failed by remember(item, vm.previewGeneration) { mutableStateOf(false) }
    LaunchedEffect(item, vm.previewGeneration) {
        failed = false
        val bytes = vm.bytes(item, TEXT_LIMIT)
        if (bytes == null) failed = true
        else preview = withContext(Dispatchers.Default) { TextPreview(bytes, item.entry.version.size) }
    }
    val doc = preview ?: return ReaderStatus(failed)
    val md = item.entry.extension in setOf("md", "markdown")
    var formatted by remember { mutableStateOf(md) }
    var wrap by remember { mutableStateOf(true) }
    var size by remember { mutableIntStateOf(15) }
    Row(Modifier.horizontalScroll(rememberScrollState()).padding(horizontal = 8.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        for (delta in listOf(-2, 2)) {
            val label = stringResource(if (delta < 0) R.string.font_smaller else R.string.font_larger)
            TextButton({ size += delta }, Modifier.semantics { contentDescription = label },
                enabled = size + delta in 9..33, contentPadding = PaddingValues(4.dp)) {
                Text(if (delta < 0) "A−" else "A+")
            }
        }
        FilterChip(wrap, { wrap = !wrap }, { Text(stringResource(R.string.wrap_lines)) })
        if (md) FilterChip(formatted, { formatted = !formatted }, { Text(stringResource(R.string.markdown)) })
        GlyphButton(Glyph.Copy, R.string.copy_text) { copyText(context, item.entry.name, doc.content) }
    }
    if (doc.truncated) Surface(color = Color(0xffffebce)) {
        Text(stringResource(R.string.text_truncated), Modifier.fillMaxWidth().padding(12.dp))
    }
    val scroll = rememberScrollState()
    LazyColumn(Modifier.fillMaxSize().then(if (wrap) Modifier else Modifier.horizontalScroll(scroll)),
        contentPadding = PaddingValues(16.dp)) {
        items(doc.blocks.size) { index ->
            val block = doc.blocks[index]
            val value = remember(doc, index, formatted, size) {
                val text = doc.content.substring(block.start, block.end)
                if (formatted) markdown(text, block.inFence, size) else AnnotatedString(text)
            }
            Text(value, softWrap = wrap, fontSize = size.sp, lineHeight = (size + 8).sp,
                fontFamily = if (formatted || item.entry.kind == FileKind.TEXT && !md) FontFamily.Default
                    else FontFamily.Monospace)
        }
    }
}
