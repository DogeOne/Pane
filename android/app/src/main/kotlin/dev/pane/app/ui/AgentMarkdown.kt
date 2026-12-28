package dev.pane.app.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.*
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import kotlinx.coroutines.delay

internal enum class BlockType { PARAGRAPH, HEADING, LIST, QUOTE, CODE }
internal data class MarkdownBlock(val type: BlockType, val text: String, val marker: String = "")
private val prefix = Regex("""^(#{1,3}|[-*]|\d+\.|>)\s+(.*)$""")

/** Keep unfinished fences visible during streaming and preserve indentation in copied code. */
internal fun parseMarkdown(text: String): List<MarkdownBlock> = buildList {
    val lines = text.lines()
    var i = 0
    while (i < lines.size) {
        val line = lines[i++].trimStart()
        if (line.isBlank()) continue
        if (line.startsWith("```")) {
            val start = i
            while (i < lines.size && lines[i].trim() != "```") i++
            add(MarkdownBlock(BlockType.CODE, lines.subList(start, i).joinToString("\n"), line.drop(3).trim()))
            i++
            continue
        }
        val match = prefix.matchEntire(line)
        if (match == null) {
            val start = i - 1
            while (i < lines.size) {
                val next = lines[i].trimStart()
                if (next.isBlank() || next.startsWith("```") || prefix.matches(next)) break
                i++
            }
            add(MarkdownBlock(BlockType.PARAGRAPH, lines.subList(start, i).joinToString("\n")))
        } else {
            val (marker, content) = match.destructured
            val type = when {
                marker.startsWith('#') -> BlockType.HEADING
                marker == ">" -> BlockType.QUOTE
                else -> BlockType.LIST
            }
            add(MarkdownBlock(type, content, marker))
        }
    }
}

private val inlinePattern = Regex("""`([^`\n]+)`|\*\*([^*\n]+)\*\*|\*([^*\n]+)\*""")

internal fun markdownInline(text: String) = buildAnnotatedString {
    var pos = 0
    for (match in inlinePattern.findAll(text)) {
        append(text.substring(pos, match.range.first))
        val groups = match.groupValues
        when {
            groups[1].isNotEmpty() -> withStyle(SpanStyle(fontFamily = FontFamily.Monospace,
                color = Color(0xff075c51), background = Color(0xffdef2eb))) { append(groups[1]) }
            groups[2].isNotEmpty() -> withStyle(SpanStyle(fontWeight = FontWeight.Bold)) { append(groups[2]) }
            else -> withStyle(SpanStyle(fontStyle = FontStyle.Italic)) { append(groups[3]) }
        }
        pos = match.range.last + 1
    }
    append(text.substring(pos))
}

@Composable internal fun AgentMarkdown(text: String) {
    val typography = MaterialTheme.typography
    Column(Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(7.dp)) {
        for (block in remember(text) { parseMarkdown(text) }) {
            if (block.type == BlockType.CODE) {
                CodePanel(block.text, block.marker.ifBlank { stringResource(R.string.agent_code) })
                continue
            }
            val style = when (block.type) {
                BlockType.HEADING -> when (block.marker.length) {
                    1 -> typography.headlineSmall
                    2 -> typography.titleLarge
                    else -> typography.titleMedium
                }.copy(fontWeight = FontWeight.Bold)
                else -> typography.bodyMedium
            }
            Row(Modifier.fillMaxWidth().height(IntrinsicSize.Min)) {
                when (block.type) {
                    BlockType.QUOTE -> Box(Modifier.padding(end = 10.dp).width(3.dp)
                        .fillMaxHeight().background(MaterialTheme.colorScheme.primary))
                    BlockType.LIST -> Text(if (block.marker.endsWith('.')) block.marker else "•",
                        Modifier.padding(end = 8.dp), style = style, color = MaterialTheme.colorScheme.primary)
                    else -> Unit
                }
                Text(remember(block.text) { markdownInline(block.text) }, style = style)
            }
        }
    }
}

@Composable internal fun CopyAction(text: String, label: String = stringResource(R.string.agent_copy),
                                    tint: Color = MaterialTheme.colorScheme.primary) {
    val context = LocalContext.current
    var copied by remember(text) { mutableStateOf(false) }
    if (copied) LaunchedEffect(Unit) { delay(1_500); copied = false }
    TextButton({ copied = copyText(context, label, text) }, contentPadding = PaddingValues(horizontal = 8.dp),
        colors = ButtonDefaults.textButtonColors(contentColor = tint)) {
        Icon(if (copied) Glyph.Check.image else Glyph.Copy.image, null, Modifier.size(15.dp))
        Spacer(Modifier.width(5.dp))
        Text(if (copied) stringResource(R.string.copied) else label, style = MaterialTheme.typography.labelMedium)
    }
}

@Composable internal fun CodePanel(text: String, label: String) {
    Surface(Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium, color = Color(0xff162924)) {
        Column(Modifier.padding(horizontal = 12.dp).padding(bottom = 12.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(label, Modifier.weight(1f), color = Color(0xffb7d5ca), style = MaterialTheme.typography.labelMedium,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
                CopyAction(text, tint = Color(0xff91f0d2))
            }
            Text(text, Modifier.horizontalScroll(rememberScrollState()), softWrap = false,
                color = Color(0xffeff8f6), style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
        }
    }
}

internal enum class DiffKind { ADD, REMOVE, HUNK, CONTEXT }

internal fun diffKind(line: String): DiffKind = when {
    line.startsWith("@@") -> DiffKind.HUNK
    line.startsWith("+++ ") || line.startsWith("--- ") -> DiffKind.CONTEXT
    line.startsWith('+') -> DiffKind.ADD
    line.startsWith('-') -> DiffKind.REMOVE
    else -> DiffKind.CONTEXT
}

internal data class DiffSummary(val additions: Int, val removals: Int)

internal fun diffSummary(text: String): DiffSummary {
    var added = 0
    var removed = 0
    for (line in text.lineSequence()) when (diffKind(line)) {
        DiffKind.ADD -> added++
        DiffKind.REMOVE -> removed++
        else -> Unit
    }
    return DiffSummary(added, removed)
}

@Composable internal fun DiffPreview(text: String) {
    val lines = remember(text) { text.lines() }
    BoxWithConstraints(Modifier.fillMaxWidth()) {
        val minWidth = maxWidth
        Column(Modifier.horizontalScroll(rememberScrollState()).widthIn(min = minWidth).width(IntrinsicSize.Max)) {
            for (line in lines) {
                val (ink, background) = when (diffKind(line)) {
                    DiffKind.ADD -> Color(0xff14643c) to Color(0xffdef6e7)
                    DiffKind.REMOVE -> Color(0xff9e2132) to Color(0xffffe5e8)
                    DiffKind.HUNK -> Color(0xff18647e) to Color(0xffdff3fa)
                    DiffKind.CONTEXT -> Color(0xff354442) to Color(0xfff3f6f5)
                }
                Text(line, Modifier.fillMaxWidth().background(background).padding(horizontal = 8.dp, vertical = 1.dp),
                    color = ink, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall,
                    softWrap = false)
            }
        }
    }
}
