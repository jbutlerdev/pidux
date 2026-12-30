package dev.pidux.ui

import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.pidux.api.PiduxApi
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

/**
 * A user-attached image inside a chat bubble. Bytes come from the daemon's
 * attachment url (normal — ingest extracted the blob) or inline base64
 * (older daemons). Tap opens the full-screen viewer.
 */
@Composable
fun AttachedImage(img: MsgImage, api: PiduxApi, onDecoded: (ImageBitmap) -> Unit = {}, onClick: () -> Unit,
                  w: androidx.compose.ui.unit.Dp = 240.dp, h: androidx.compose.ui.unit.Dp = 170.dp) {
    var bmp by remember(img) { mutableStateOf<ImageBitmap?>(null) }
    var failed by remember(img) { mutableStateOf(false) }
    LaunchedEffect(img) {
        runCatching {
            withContext(Dispatchers.IO) {
                val bytes = img.url?.let { runCatching { api.attachmentBytes(it) }.getOrNull() }
                    ?: img.data?.let { android.util.Base64.decode(it, android.util.Base64.DEFAULT) }
                bytes?.let {
                    val opts = android.graphics.BitmapFactory.Options().apply {
                        inJustDecodeBounds = true
                    }
                    android.graphics.BitmapFactory.decodeByteArray(bytes, 0, bytes.size, opts)
                    // decode at ~2x the display size (thumbnails stay cheap)
                    val target = maxOf(w.value, h.value).toInt() * 2
                    var sample = 1
                    while (opts.outWidth / (sample * 2) > target && opts.outHeight / (sample * 2) > target) {
                        sample *= 2
                    }
                    val o = android.graphics.BitmapFactory.Options().apply { inSampleSize = sample }
                    android.graphics.BitmapFactory.decodeByteArray(bytes, 0, bytes.size, o)
                        ?.asImageBitmap()
                }
            }
        }.onSuccess { bmp = it; it?.let(onDecoded) }.onFailure { failed = true }
    }
    val b = bmp
    if (b != null) {
        Image(
            bitmap = b,
            contentDescription = "attached image",
            contentScale = ContentScale.Crop,
            modifier = Modifier
                .widthIn(max = w)
                .height(h)
                .clip(RoundedCornerShape(12.dp))
                .clickable(onClick = onClick),
        )
    } else if (failed) {
        Box(
            Modifier.size(width = w, height = h)
                .clip(RoundedCornerShape(12.dp))
                .background(MaterialTheme.colorScheme.surfaceVariant),
            contentAlignment = Alignment.Center,
        ) {
            Text("⟨image unavailable⟩", style = MaterialTheme.typography.labelMedium)
        }
    } else {
        Box(
            Modifier.size(width = w, height = h)
                .clip(RoundedCornerShape(12.dp))
                .background(MaterialTheme.colorScheme.surfaceVariant),
            contentAlignment = Alignment.Center,
        ) { CircularProgressIndicator(Modifier.size(22.dp), strokeWidth = 2.dp) }
    }
}

/** Full-screen image viewer: black backdrop, tap anywhere to dismiss. */
@Composable
fun ImageViewer(bitmap: ImageBitmap, onDismiss: () -> Unit) {
    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false),
    ) {
        Box(
            Modifier
                .fillMaxSize()
                .background(androidx.compose.ui.graphics.Color.Black)
                .clickable(onClick = onDismiss),
            contentAlignment = Alignment.Center,
        ) {
            Image(
                bitmap = bitmap,
                contentDescription = "attached image (full screen)",
                contentScale = ContentScale.Fit,
                modifier = Modifier.fillMaxWidth().padding(8.dp),
            )
        }
    }
}
