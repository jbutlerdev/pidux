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
import android.util.Patterns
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

/** Wrap bare URLs (no [text](url) syntax) in URLSpans so the tap detector
 * opens them, tinted like markdown links. Ranges already linked, or inside
 * code (Markwon's monospace TypefaceSpan), are left alone. */
private fun linkifyBare(sp: Spannable, color: Int) {
    val covered = BooleanArray(sp.length)
    sp.getSpans(0, sp.length, URLSpan::class.java).forEach { u ->
        val st = sp.getSpanStart(u)
        val en = sp.getSpanEnd(u)
        if (st >= 0 && en > st) for (i in st until minOf(en, sp.length)) covered[i] = true
    }
    val m = Patterns.WEB_URL.matcher(sp)
    while (m.find()) {
        val s = m.start()
        val e = m.end()
        if (covered[s]) continue
        // leave code alone (Markwon marks code with CodeSpan/CodeBlockSpan,
        // not TypefaceSpan — confirmed on-device via logcat)
        if (sp.getSpans(s, e, Any::class.java).any {
                it is android.text.style.TypefaceSpan ||
                    it.javaClass.simpleName.contains("Code", ignoreCase = true)
            }) continue
        var url = m.group() ?: continue
        if (!url.startsWith("http://") && !url.startsWith("https://")) url = "https://$url"
        sp.setSpan(URLSpan(url), s, e, Spannable.SPAN_EXCLUSIVE_EXCLUSIVE)
        sp.setSpan(android.text.style.ForegroundColorSpan(color), s, e, Spannable.SPAN_EXCLUSIVE_EXCLUSIVE)
    }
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
    linkColor: Color = MaterialTheme.colorScheme.primary,
) {
    val context = LocalContext.current
    val uriHandler = LocalUriHandler.current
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
                        // getText(), not `text`: inside TextView.apply{} the
                        // composable's `text: String` parameter SHADOWS the
                        // TextView property — the cast then always failed and
                        // no link was ever hittable (found on-device).
                        val spans = (getText() as? Spannable)
                            ?.getSpans(off, off, URLSpan::class.java) ?: return null
                        return spans.firstOrNull()?.url
                    }
                    fun consume(): Boolean {
                        val u = pending ?: return false
                        pending = null
                        runCatching { uriHandler.openUri(u) }
                            .onFailure { android.util.Log.w("pidux-link", "open failed", it) }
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
                // render, then auto-link bare URLs (Markwon only links
                // explicit [text](url); the tap detector already handles
                // any URLSpan, so linked spans are instantly clickable)
                val rendered = markwon.toMarkdown(text) as? Spannable
                if (rendered != null) {
                    linkifyBare(rendered, linkColor.toArgb())
                    // SPANNABLE, not the default (which can hand back a plain
                    // String copy — then the tap detector finds no URLSpans
                    // ever; confirmed on-device: text=String)
                    tv.setText(rendered, android.widget.TextView.BufferType.SPANNABLE)
                } else {
                    markwon.setMarkdown(tv, text)
                }
            }
        },
        modifier = modifier,
    )
}
