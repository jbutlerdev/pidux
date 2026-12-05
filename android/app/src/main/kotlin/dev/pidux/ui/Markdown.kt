package dev.pidux.ui

import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.viewinterop.AndroidView
import android.widget.TextView
import io.noties.markwon.Markwon

/** Plain text that can be selected (native handles + copy menu), like a TextView. */
@Composable
fun SelectableText(
    text: String,
    color: Color,
    modifier: Modifier = Modifier,
    textSizeSp: Float = 15f,
    monospace: Boolean = false,
) {
    val context = LocalContext.current
    AndroidView(
        factory = { ctx ->
            TextView(ctx).apply {
                setTextIsSelectable(true)
                textSize = textSizeSp
                setLineSpacing(0f, 1.12f)
            }
        },
        update = { tv ->
            if (tv.getTag(1) != text) {
                tv.setTag(1, text)
                tv.setTextColor(color.toArgb())
                tv.typeface = if (monospace) android.graphics.Typeface.MONOSPACE
                              else android.graphics.Typeface.DEFAULT
                tv.text = text
            }
        },
        modifier = modifier,
    )
}

/**
 * Markdown-rendered text using Markwon in a selectable TextView.
 * Selection works exactly like selecting text in any native view.
 */
@Composable
fun MarkdownText(
    text: String,
    color: Color,
    modifier: Modifier = Modifier,
    textSizeSp: Float = 15f,
) {
    val context = LocalContext.current
    val markwon = androidx.compose.runtime.remember(context) { Markwon.create(context) }
    AndroidView(
        factory = { ctx ->
            TextView(ctx).apply {
                setTextIsSelectable(true)
                setTextColor(color.toArgb())
                textSize = textSizeSp
                setLineSpacing(0f, 1.12f)
            }
        },
        update = { tv ->
            if (tv.getTag(1) != text) {
                tv.setTag(1, text)
                tv.setTextColor(color.toArgb())
                markwon.setMarkdown(tv, text)
            }
        },
        modifier = modifier,
    )
}
