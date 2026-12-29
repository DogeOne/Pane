package dev.pane.app

import dev.pane.app.player.SubtitleCue
import dev.pane.app.player.WebVttParser
import org.junit.Assert.*
import org.junit.Test

class WebVttParserTest {
    @Test fun boundaryIndexMatchesFilteringInBothDirectionsAndReusesResultsBetweenEvents() {
        val cues = listOf(SubtitleCue(50, 100, "later"), SubtitleCue(10, 80, "first"),
            SubtitleCue(10, 50, "early end"), SubtitleCue(50, 80, "simultaneous"))
        val index = dev.pane.app.player.CaptionIndex(cues)
        for (at in listOf(0L, 9, 10, 11, 49, 50, 79, 80, 99, 100, 500, 50, 10, 0, 51))
            assertEquals(WebVttParser.activeAt(cues, at), index.at(at))
        assertSame(index.at(51), index.at(79))
    }

    @Test fun parsesFfmpegAndLongTimestampsAndCleansMultilineText() {
        val vtt = """
            WEBVTT - movie

            1
            00:00.500 --> 00:02.100 align:start position:10%
            <v Alice><b>Hi</b> &amp; <c.yellow>你好</c>
            {\an8}<i>second</i><br/>line\N&lt;3

            101:22:33.456 --> 101:22:34.567
            <00:00:01.000>last
        """.trimIndent()
        assertEquals(listOf(
            SubtitleCue(500, 2100, "Hi & 你好\nsecond\nline\n<3"),
            SubtitleCue(364_953_456, 364_954_567, "last")
        ), WebVttParser.parse("\uFEFF" + vtt.replace("\n", "\r\n")))
    }

    @Test fun overlappingCuesUseOriginalTimeAcrossBoundariesAndBackwardSeeks() {
        val cues = WebVttParser.parse("""
            WEBVTT

            00:01:12.000 --> 00:01:17.001
            A

            01:13.000 --> 01:15.000
            B

            01:13.000 --> 01:16.000
            C
        """.trimIndent())
        fun at(ms: Long) = WebVttParser.activeAt(cues, ms).map { it.text }
        assertTrue(at(999).isEmpty())
        assertEquals(listOf("A"), at(72_000))
        assertEquals(listOf("A", "B", "C"), at(73_000))
        assertEquals(listOf("A", "C"), at(75_000))
        assertEquals(listOf("A"), at(77_000))
        assertTrue(at(77_001).isEmpty())
        assertEquals(listOf("A", "B", "C"), at(74_999))
    }

    @Test fun metadataAndMalformedBlocksCannotHideLaterCues() {
        val cues = WebVttParser.parse("""
            WEBVTT

            NOTE test
            00:00.000 --> 00:03.000
            not a cue

            STYLE
            ::cue { color: blue; }

            00:60.000 --> 01:01.000
            invalid seconds

            999999999999999999:00:00.000 --> 00:00.001
            overflow

            00:02.000 --> 00:01.000
            reversed

            00:02.000 --> 00:03.000
            <i></i>

            00:03.000 --> 00:04.000
            valid
        """.trimIndent())
        assertEquals(listOf(SubtitleCue(3000, 4000, "valid")), cues)
        assertThrows(IllegalArgumentException::class.java) { WebVttParser.parse("not vtt") }
    }
}
