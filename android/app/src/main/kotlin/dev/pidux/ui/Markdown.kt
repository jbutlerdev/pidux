package dev.pidux.ui

import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.viewinterop.AndroidView
import android.widget.TextView
import io.noties.markwon.Markwon
import io.noties.markwon.core.CorePlugin
import io.noties.markwon.ext.tables.TablePlugin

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
    var applied = remember { "" }
    AndroidView(
        factory = { ctx ->
            TextView(ctx).apply {
                setTextIsSelectable(true)
                textSize = textSizeSp
                setLineSpacing(0f, 1.12f)
            }
        },
        update = { tv ->
            if (applied != text) {
                applied = text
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
    // Markwon with the official tables extension — no hand-rolled parsing
    val markwon = remember(context) {
        Markwon.builder(context)
            .usePlugin(CorePlugin.create())
            .usePlugin(TablePlugin.create(context))
            .build()
    }
    var applied = remember { "" }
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
            if (applied != text) {
                applied = text
                tv.setTextColor(color.toArgb())
                markwon.setMarkdown(tv, text)
            }
        },
        modifier = modifier,
    )
}
