package dev.pane.app

import dev.pane.app.api.*
import dev.pane.app.ui.*
import org.junit.Assert.*
import org.junit.Test
import java.time.Instant

class ExplorerTest {
    private fun file(name: String, size: Long = 1, directory: Boolean = false) =
        Entry("id", fileVersion(size).copy(mtimeUnixNano = -size), name, directory, Instant.MAX)

    @Test fun naturalOrderingHandlesCaseChineseNamesAndUnboundedNumericRuns() {
        val comparator = WindowsNaturalComparator()
        val names = listOf("第10集", "第2集", "第1集", "第" + "9".repeat(80) + "集", "第12集")
        assertEquals(listOf("第1集", "第2集", "第10集", "第12集", names[3]),
            names.map { file(it) }.sortedWith(comparator).map { it.name })
        assertTrue(comparator.compare(file("File002part3"), file("file2Part10")) < 0)
        assertEquals(0, comparator.compare(file("X017"), file("x17")))
        assertTrue(comparator.compare(file("name"), file("name2")) < 0)
    }

    @Test fun foldersLeadBothDirectionsAndSecondaryNamesRemainNatural() {
        val folder = file("Z", directory = true)
        val low = file("a.txt", 1)
        val high = file("b.jpg", 3)
        val items = listOf(low, high, folder)
        for (by in SortBy.entries) for (order in SortOrder.entries) {
            val sorted = items.sortedWith(WindowsNaturalComparator(by, order))
            assertSame(folder, sorted.first())
            val lowFirst = (by == SortBy.NAME || by == SortBy.SIZE) == (order == SortOrder.ASC)
            assertSame(if (lowFirst) low else high, sorted[1])
        }
    }

    @Test fun framesMapUnevenSamplesToExactRowMajorRectsAtBothEndsAndInTheMiddle() {
        val times = (0L..23L).map { it * it * 10 }
        fun rect(ms: Long) = frameRect(frameIndex(times, ms), 6, 160, 90)
        assertEquals(FrameRect(0, 0, 160, 90), rect(0))
        assertEquals(FrameRect(0, 180, 160, 90), rect(times[12]))
        assertEquals(FrameRect(800, 90, 160, 90), rect(times[12] - 1))
        assertEquals(FrameRect(800, 270, 160, 90), rect(5412000))
        assertEquals("1:30:12", stamp(5412000))
    }

    @Test fun knownPreviewTypesAreCaseInsensitiveButDirectoriesAndNonMediaNeverFetch() {
        for (ext in "jpg jpeg png webp gif bmp heic heif avif".split(" ")) assertTrue(file("A.${ext.uppercase()}").isImage)
        assertTrue(file("VIDEO.MKV").isVideo)
        assertFalse(file("A.png", directory = true).isImage)
        assertFalse(file("A.mp4", directory = true).isVideo)
        assertFalse(file("notes.doc").isVideo)
    }
}
