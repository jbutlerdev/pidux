package dev.pidux.ui

import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.viewinterop.AndroidView
import android.text.Spannable
import android.text.style.URLSpan
import android.view.GestureDetector
import android.view.MotionEvent
import android.widget.TextView
import io.noties.markwon.AbstractMarkwonPlugin
import io.noties.markwon.Markwon
import io.noties.markwon.core.CorePlugin
import io.noties.markwon.core.MarkwonTheme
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
    val uriHandler = LocalUriHandler.current
    val linkColor = MaterialTheme.colorScheme.primary
    // Markwon with the official tables extension — no hand-rolled parsing.
    // Links: CorePlugin emits URLSpans, but a selectable TextView routes
    // touches to the selection system, so spans never activate on their
    // own; a single-tap detector opens the URL under the finger while
    // drags still select text normally (LinkMovementMethod would trade
    // one for the other). Link color comes from the Material primary.
    val markwon = remember(context, linkColor) {
        Markwon.builder(context)
            .usePlugin(CorePlugin.create())
            .usePlugin(TablePlugin.create(context))
            .usePlugin(object : AbstractMarkwonPlugin() {
                override fun configureTheme(builder: MarkwonTheme.Builder) {
                    builder.linkColor(linkColor.toArgb())
                }
            })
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
                val tap = object : GestureDetector.SimpleOnGestureListener() {
                    var pending: String? = null
                    override fun onSingleTapUp(e: MotionEvent): Boolean {
                        pending = urlAt(e.x, e.y)
                        return pending != null
                    }
                    fun urlAt(px: Float, py: Float): String? {
                        val l = layout ?: return null
                        val x = px.toInt() - totalPaddingLeft + scrollX
                        val y = py.toInt() - totalPaddingTop + scrollY
                        val line = l.getLineForVertical(y)
                        // taps in the trailing whitespace past end-of-line
                        // snap to the last char — don't let them click
                        if (x > l.getLineRight(line)) return null
                        val off = l.getOffsetForHorizontal(line, x.toFloat())
                        val spans = (text as? Spannable)
                            ?.getSpans(off, off, URLSpan::class.java) ?: return null
                        return spans.firstOrNull()?.url
                    }
                    fun consume(): Boolean {
                        val u = pending ?: return false
                        pending = null
                        runCatching { uriHandler.openUri(u) }
                        return true
                    }
                }
                val gd = GestureDetector(ctx, tap)
                setOnTouchListener { _, ev ->
                    val handled = gd.onTouchEvent(ev)
                    // consume the click once a link tap is recognized so
                    // selection does not also start under the finger
                    if (ev.action == MotionEvent.ACTION_UP && tap.consume()) true
                    else handled
                }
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
