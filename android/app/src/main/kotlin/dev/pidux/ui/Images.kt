package dev.pidux.ui

import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.widthIn
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Download
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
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
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.pidux.api.PiduxApi
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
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

/**
 * Full-screen image viewer: black backdrop, pinch to zoom (pan while
 * zoomed), tap anywhere to dismiss at scale 1. When the source MsgImage
 * and api are given, offers Save — the original bytes go to the gallery's
 * Pictures/pidux folder (no permission needed on API 29+).
 */
@Composable
fun ImageViewer(bitmap: ImageBitmap, onDismiss: () -> Unit,
                image: MsgImage? = null, api: PiduxApi? = null) {
    val ctx = androidx.compose.ui.platform.LocalContext.current
    val scope = androidx.compose.runtime.rememberCoroutineScope()
    var scale by androidx.compose.runtime.remember { mutableStateOf(1f) }
    var offset by androidx.compose.runtime.remember { mutableStateOf(Offset.Zero) }
    var saving by androidx.compose.runtime.remember { mutableStateOf(false) }
    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false),
    ) {
        Box(
            Modifier
                .fillMaxSize()
                .background(androidx.compose.ui.graphics.Color.Black)
                // tap only closes when not zoomed; while zoomed it pans
                .clickable(enabled = scale <= 1.01f, onClick = onDismiss),
            contentAlignment = Alignment.Center,
        ) {
            Image(
                bitmap = bitmap,
                contentDescription = "attached image (full screen)",
                contentScale = ContentScale.Fit,
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(8.dp)
                    .graphicsLayer {
                        scaleX = scale; scaleY = scale
                        translationX = offset.x; translationY = offset.y
                    }
                    .pointerInput(Unit) {
                        detectTransformGestures { _, pan, zoom, _ ->
                            scale = (scale * zoom).coerceIn(1f, 6f)
                            offset = if (scale > 1.01f) offset + pan else Offset.Zero
                        }
                    },
            )
            Row(Modifier.align(Alignment.TopEnd).padding(12.dp)) {
                if (image != null && api != null) {
                    IconButton(onClick = {
                        if (saving) return@IconButton
                        saving = true
                        scope.launch {
                            val ok = runCatching {
                                val bytes = withContext(Dispatchers.IO) {
                                    image.url?.let { api.attachmentBytes(it) }
                                        ?: image.data?.let { android.util.Base64.decode(it, android.util.Base64.DEFAULT) }
                                } ?: error("no bytes")
                                withContext(Dispatchers.IO) { saveToGallery(ctx, bytes, image.mime) }
                                true
                            }.getOrDefault(false)
                            android.widget.Toast.makeText(ctx,
                                if (ok) "Saved to Pictures/pidux" else "Save failed",
                                android.widget.Toast.LENGTH_SHORT).show()
                            saving = false
                        }
                    }) {
                        if (saving) Box(Modifier.size(24.dp), contentAlignment = Alignment.Center) {
                            CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                        } else {
                            Icon(Icons.Filled.Download, "Save image",
                                tint = androidx.compose.ui.graphics.Color.White)
                        }
                    }
                }
                IconButton(onClick = onDismiss) {
                    Icon(Icons.Filled.Close, "Close",
                        tint = androidx.compose.ui.graphics.Color.White)
                }
            }
        }
    }
}

/** Write bytes into the shared Pictures collection via MediaStore (scoped
 *  storage; no WRITE_EXTERNAL_STORAGE needed on API 29+). */
private fun saveToGallery(ctx: android.content.Context, bytes: ByteArray, mime: String) {
    if (android.os.Build.VERSION.SDK_INT < 29) error("API 29+ required")
    val ext = if (mime.contains("png")) "png" else "jpg"
    val values = android.content.ContentValues().apply {
        put(android.provider.MediaStore.Images.Media.DISPLAY_NAME,
            "pidux-${System.currentTimeMillis()}.$ext")
        put(android.provider.MediaStore.Images.Media.MIME_TYPE, mime)
        put(android.provider.MediaStore.Images.Media.RELATIVE_PATH, "Pictures/pidux")
    }
    val uri = ctx.contentResolver.insert(
        android.provider.MediaStore.Images.Media.EXTERNAL_CONTENT_URI, values) ?: error("insert")
    ctx.contentResolver.openOutputStream(uri)?.use { it.write(bytes) } ?: error("open stream")
}
