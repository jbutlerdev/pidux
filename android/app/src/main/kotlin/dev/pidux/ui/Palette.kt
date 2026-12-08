package dev.pidux.ui

import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance

/** Parse a user-entered hex color (#RGB/#RRGGBB/#AARRGGBB); null on junk. */
fun hexOrNull(s: String?): Color? {
    if (s.isNullOrBlank()) return null
    return try { Color(android.graphics.Color.parseColor(s)) } catch (e: Exception) { null }
}

/** Readable foreground (black/white) for a user-chosen background. */
fun contentOn(c: Color): Color = if (c.luminance() > 0.5f) Color.Black else Color.White
