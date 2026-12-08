package dev.pidux.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp

// Markdown tables are rendered as native Compose layouts, not Markwon's
// TablePlugin: its TableRowSpan (a ReplacementSpan) measures cell layouts
// at one width and draws them at another inside width-capped chat bubbles,
// which overlaps wrapped rows. A Compose table cannot drift because the
// layout system measures and draws in the same pass.

sealed class Seg {
    data class Text(val s: String) : Seg()
    data class Table(val headers: List<String>, val rows: List<List<String>>) : Seg()
}

private val sepLine = Regex("^\\s*\\|?[\\s:|-]*-[\\s:|-]*\\|?\\s*$")

/** Split markdown into text and pipe-table segments. A table is two or
 * more `|`-bearing lines whose second line is the |---|---| separator. */
fun parseTables(src: String): List<Seg> {
    val lines = src.lines()
    val out = mutableListOf<Seg>()
    val buf = mutableListOf<String>()
    fun flush() {
        if (buf.isNotEmpty()) { out.add(Seg.Text(buf.joinToString("\n"))); buf.clear() }
    }
    var i = 0
    while (i < lines.size) {
        val l = lines[i]
        val next = lines.getOrNull(i + 1)
        if (l.contains('|') && next != null && next.contains('-') && sepLine.matches(next)) {
            // consume the whole table block
            val header = splitRow(l)
            i += 2
            val rows = mutableListOf<List<String>>()
            while (i < lines.size && lines[i].contains('|') && lines[i].isNotBlank()) {
                rows.add(splitRow(lines[i])); i++
            }
            flush()
            out.add(Seg.Table(header, rows))
        } else {
            buf.add(l); i++
        }
    }
    flush()
    return out
}

private fun splitRow(line: String): List<String> {
    var s = line.trim()
    if (s.startsWith("|")) s = s.substring(1)
    if (s.endsWith("|")) s = s.substring(0, s.length - 1)
    return s.split('|').map { cell(it) }
}

// Light inline cleanup for cells: strip bold/code markers.
private fun cell(s: String): String =
    s.trim().replace(Regex("""\*\*(.+?)\*\*"""), "$1").replace(Regex("""`(.+?)`"""), "$1")

@Composable
fun DataTable(headers: List<String>, rows: List<List<String>>, color: Color,
              modifier: Modifier = Modifier) {
    val cols = headers.size
    if (cols == 0) return
    // column weights proportional to the longest content (min 3 chars)
    val weights = (0 until cols).map { c ->
        maxOf(7, headers.getOrElse(c) { "" }.length,
              rows.maxOfOrNull { it.getOrElse(c) { "" }.length } ?: 7).toFloat()
    }
    val outline = MaterialTheme.colorScheme.outline
    Column(
        Modifier.fillMaxWidth().then(modifier)
            .border(1.dp, outline, RoundedCornerShape(6.dp)),
    ) {
        Row(Modifier.fillMaxWidth().background(MaterialTheme.colorScheme.surfaceVariant)) {
            headers.forEachIndexed { c, h ->
                Text(h, Modifier.weight(weights[c]).padding(6.dp),
                     style = MaterialTheme.typography.bodyMedium,
                     fontWeight = FontWeight.SemiBold, color = color)
            }
        }
        rows.forEach { r ->
            HorizontalDivider(thickness = 1.dp, color = outline)
            Row(Modifier.fillMaxWidth()) {
                (0 until cols).forEach { c ->
                    Text(r.getOrElse(c) { "" }, Modifier.weight(weights[c]).padding(6.dp),
                         style = MaterialTheme.typography.bodyMedium, color = color)
                }
            }
        }
    }
}

/** Message body: markdown text segments via Markwon, tables via Compose. */
@Composable
fun MessageContent(text: String, color: Color, linkColor: Color,
                   textSizeSp: Float = 15f) {
    val segs = remember(text) { parseTables(text) }
    Column(Modifier.fillMaxWidth()) {
        segs.forEach { s ->
            when (s) {
                is Seg.Text -> if (s.s.isNotBlank())
                    MarkdownText(s.s, color, textSizeSp = textSizeSp, linkColor = linkColor)
                is Seg.Table -> DataTable(s.headers, s.rows, color)
            }
        }
    }
}
