package dev.pane.app.ui

import android.util.Xml
import org.xmlpull.v1.XmlPullParser
import java.io.ByteArrayOutputStream
import java.util.zip.ZipInputStream

internal const val OFFICE_LIMIT = 24 shl 20
internal data class Paragraph(val text: String, val heading: Boolean = false, val table: Boolean = false)
internal data class SheetRow(val number: Int, val cells: List<String>)
internal data class Sheet(val name: String, val rows: List<SheetRow>)
internal data class OfficeDocument(val paragraphs: List<Paragraph> = emptyList(), val sheets: List<Sheet> = emptyList())

internal object OfficeParser {
    private val worksheet = Regex("xl/worksheets/sheet[0-9]+[.]xml")
    private const val WORKBOOK = "xl/workbook.xml"
    private const val RELS = "xl/_rels/workbook.xml.rels"
    private const val STRINGS = "xl/sharedStrings.xml"
    private const val WORD = "word/document.xml"

    // Count bytes actually inflated across *all* entries, including images and ignored directories.
    // No paths, relationships, external entities or embedded objects are ever opened.
    fun parse(data: ByteArray, excel: Boolean): OfficeDocument {
        require(data.size <= OFFICE_LIMIT)
        val parts = mutableMapOf<String, ByteArray>()
        ZipInputStream(data.inputStream()).use { zip ->
            var remaining = 16 shl 20
            var entries = 0
            val buffer = ByteArray(8192)
            while (true) {
                val entry = zip.nextEntry ?: break
                require(++entries <= 1024 && entry.size <= remaining && entry.name.length <= 512)
                val name = entry.name
                val keep = if (excel) name in listOf(WORKBOOK, RELS, STRINGS) || worksheet.matches(name) else name == WORD
                val output = if (keep) ByteArrayOutputStream() else null
                while (true) {
                    val n = zip.read(buffer)
                    if (n < 0) break
                    remaining -= n
                    require(remaining >= 0)
                    output?.write(buffer, 0, n)
                }
                if (output != null) require(parts.put(name, output.toByteArray()) == null)
            }
        }
        if (!excel) return OfficeDocument(paragraphs = paragraphs(parts.getValue(WORD)))
        val strings = parts[STRINGS]?.let(::strings).orEmpty()
        val targets = mutableMapOf<String, String>()
        parts[RELS]?.xml { start ->
            if (start && name == "Relationship") {
                val target = attr("Target") ?: return@xml
                targets[checkNotNull(attr("Id"))] = if (target.startsWith('/')) target.drop(1) else "xl/$target"
            }
        }
        val sheets = mutableListOf<Sheet>()
        val used = mutableSetOf<String>()
        var cells = 0
        parts.getValue(WORKBOOK).xml { start ->
            if (start && name == "sheet") {
                require(sheets.size < 128)
                val target = targets[attr("id")] ?: "xl/worksheets/sheet${attr("sheetId") ?: sheets.size + 1}.xml"
                require(worksheet.matches(target) && used.add(target))
                val rows = rows(parts.getValue(target), strings) { count ->
                    cells += count
                    require(cells <= 200_000)
                }
                sheets.add(Sheet(checkNotNull(attr("name")), rows))
            }
        }
        require(sheets.isNotEmpty())
        return OfficeDocument(sheets = sheets)
    }

    private fun XmlPullParser.attr(key: String): String? {
        for (i in 0 until attributeCount) if (getAttributeName(i) == key) return getAttributeValue(i)
        return null
    }

    private fun ByteArray.xml(tag: XmlPullParser.(Boolean) -> Unit) {
        val parser = Xml.newPullParser()
        parser.setFeature(XmlPullParser.FEATURE_PROCESS_NAMESPACES, true)
        parser.setFeature(XmlPullParser.FEATURE_PROCESS_DOCDECL, false)
        parser.setInput(inputStream(), null)
        var tokens = 0
        while (true) {
            val event = parser.nextToken()
            require(++tokens <= 1_000_000 && parser.depth <= 64 && parser.attributeCount <= 128)
            when (event) {
                XmlPullParser.END_DOCUMENT -> return
                XmlPullParser.DOCDECL -> error("DOCTYPE")
                XmlPullParser.START_TAG -> parser.tag(true)
                XmlPullParser.END_TAG -> parser.tag(false)
            }
        }
    }

    private fun paragraphs(xml: ByteArray): List<Paragraph> = buildList {
        var text = StringBuilder()
        var row: MutableList<String>? = null
        var heading = false
        var list = false
        xml.xml { start ->
            if (start) when (name) {
                "p" -> { text = StringBuilder(); heading = false; list = false }
                "pStyle" -> {
                    val style = attr("val").orEmpty().lowercase()
                    heading = style.startsWith("heading") || style == "title"
                    list = style.startsWith("list")
                }
                "outlineLvl" -> heading = true
                "numPr" -> list = true
                "tr" -> row = mutableListOf()
                "tc" -> row?.add("")
                "t" -> text.append(nextText())
                "br" -> text.append('\n')
                "tab" -> text.append('\t')
            } else when (name) {
                "p" -> {
                    val line = (if (list) "• " else "") + text.toString()
                    val cells = row
                    require(line.length <= 32_768 && size < 100_000)
                    if (cells == null) add(Paragraph(line, heading))
                    else if (cells.isNotEmpty()) {
                        val last = cells.last()
                        require(last.length + line.length <= 32_768)
                        cells[cells.lastIndex] = if (last.isEmpty()) line else "$last $line"
                    }
                }
                "tr" -> {
                    val value = row.orEmpty().joinToString("    │    ")
                    require(value.length <= 32_768 && size < 100_000)
                    add(Paragraph(value, table = true))
                    row = null
                }
            }
        }
    }

    private fun strings(xml: ByteArray): List<String> = buildList {
        var value = StringBuilder()
        xml.xml { start ->
            if (start && name == "si") value = StringBuilder()
            if (start && name == "t") value.append(nextText())
            if (!start && name == "si") {
                require(size < 100_000 && value.length <= 32_768)
                add(value.toString())
            }
        }
    }

    private fun rows(xml: ByteArray, strings: List<String>, account: (Int) -> Unit): List<SheetRow> = buildList {
        var number = 0
        var row = mutableListOf<String>()
        var type: String? = null
        var value = StringBuilder()
        xml.xml { start ->
            if (start) when (name) {
                "row" -> {
                    number = attr("r")?.toInt() ?: (number + 1)
                    require(number in 1..1_048_576)
                    row = mutableListOf()
                }
                "c" -> {
                    type = attr("t")
                    value = StringBuilder()
                    val ref = attr("r")?.takeWhile { it in 'A'..'Z' }.orEmpty()
                    require(ref.length <= 3)
                    val column = ref.fold(0) { n, c -> n * 26 + (c - 'A') + 1 }
                    require(column <= 256 && row.size < 256)
                    while (row.size + 1 < column) row.add("")
                }
                "v", "t" -> value.append(nextText())
            } else when (name) {
                "c" -> {
                    require(value.length <= 32_768)
                    val raw = value.toString()
                    row.add(if (type == "s") strings[raw.toInt()] else raw)
                }
                "row" -> { account(row.size + 1); add(SheetRow(number, row)) }
            }
        }
    }
}
