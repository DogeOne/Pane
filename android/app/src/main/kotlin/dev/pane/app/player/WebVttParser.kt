package dev.pane.app.player

data class SubtitleCue(val startMs: Long, val endMs: Long, val text: String)

/** Times are absolute in the source movie, independent of the current HLS/fMP4 window. */
object WebVttParser {
    private val timestamp = Regex("""(?:(\d{2,12}):)?([0-5]\d):([0-5]\d)\.(\d{3})""")
    private val timing = Regex("""(\S+)\s+-->\s+(\S+)(?:\s+.*)?""")
    private val lineBreak = Regex("""<br\s*/?>|\\[Nn]""", RegexOption.IGNORE_CASE)
    private val markup = Regex("""</?[a-zA-Z][^<>\n]*>|<\d[\d:.]*>|\{\\[^{}\n]*}""")

    private fun millis(value: String): Long? {
        val match = timestamp.matchEntire(value) ?: return null
        val (hours, minutes, seconds, fraction) = match.destructured
        return (hours.toLongOrNull() ?: 0L) * 3_600_000 +
            minutes.toLong() * 60_000 + seconds.toLong() * 1_000 + fraction.toLong()
    }

    private fun clean(text: String) = text.replace(lineBreak, "\n").replace(markup, "")
        .replace("&lt;", "<").replace("&gt;", ">").replace("&nbsp;", "\u00a0")
        .replace("&lrm;", "\u200e").replace("&rlm;", "\u200f").replace("&amp;", "&").trim()

    private fun cue(lines: List<String>): SubtitleCue? {
        val first = lines.first()
        if (first == "NOTE" || first.startsWith("NOTE ") || first.startsWith("NOTE\t") ||
            first == "STYLE" || first == "REGION") return null
        val index = if ("-->" in first) 0 else 1 // optional cue identifier
        val match = timing.matchEntire(lines.getOrNull(index)?.trim() ?: return null) ?: return null
        val start = millis(match.groupValues[1]) ?: return null
        val end = millis(match.groupValues[2]) ?: return null
        if (end <= start) return null
        val text = clean(lines.subList(index + 1, lines.size).joinToString("\n"))
        return if (text.isBlank()) null else SubtitleCue(start, end, text)
    }

    fun parse(webVtt: String): List<SubtitleCue> {
        val lines = webVtt.removePrefix("\uFEFF").lineSequence().iterator()
        val header = lines.next()
        require(header == "WEBVTT" || header.startsWith("WEBVTT ") || header.startsWith("WEBVTT\t"))
        val cues = mutableListOf<SubtitleCue>()
        val block = mutableListOf<String>()
        fun flush() {
            if (block.isNotEmpty()) cue(block)?.let { cues.add(it) }
            block.clear()
        }
        for (line in lines) {
            if (line.isBlank()) flush() else block.add(line)
        }
        flush()
        return cues
    }

    // Overlapping cues may end in any order. Start is inclusive, end is exclusive.
    fun activeAt(cues: List<SubtitleCue>, positionMs: Long): List<SubtitleCue> =
        cues.filter { positionMs >= it.startMs && positionMs < it.endMs }
}

/** A cursor over sorted transitions. Walk in either direction on seeks, retaining
 * source order for simultaneous cues and never copying the full active set per boundary. */
internal class CaptionIndex(private val cues: List<SubtitleCue>) {
    private data class Boundary(val time: Long, val index: Int, val start: Boolean)
    private val boundaries = cues.flatMapIndexed { i, cue ->
        listOf(Boundary(cue.startMs, i, true), Boundary(cue.endMs, i, false))
    }.sortedBy { it.time }
    private val active = sortedSetOf<Int>()
    private var cursor = 0
    private var current = emptyList<SubtitleCue>()

    fun at(position: Long): List<SubtitleCue> {
        val before = cursor
        while (cursor < boundaries.size && boundaries[cursor].time <= position) {
            val event = boundaries[cursor++]
            if (event.start) active.add(event.index) else active.remove(event.index)
        }
        while (cursor > 0 && boundaries[cursor - 1].time > position) {
            val event = boundaries[--cursor]
            if (event.start) active.remove(event.index) else active.add(event.index)
        }
        if (before != cursor) current = active.map(cues::get)
        return current
    }
}
