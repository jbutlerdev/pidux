package dev.pidux.update

import android.content.Context
import android.content.Intent
import android.net.Uri
import android.provider.Settings
import androidx.core.content.FileProvider
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.withContext
import okhttp3.OkHttpClient
import okhttp3.Request
import java.io.File
import java.util.concurrent.TimeUnit

/**
 * In-app APK updates: download the asset GitHub already hands us and
 * hand it straight to the package installer — the browser never opens.
 *
 * The one permission that cannot be waved through programmatically is
 * "install unknown apps" for THIS app: the first update attempt sends
 * the user to the (deep-linked, one tap) system screen that grants it,
 * then the flow continues like any other install.
 */
sealed class UpdateDownload {
    object Idle : UpdateDownload()
    data class Downloading(val percent: Int, val bytes: Long, val total: Long) : UpdateDownload()
    data class Ready(val file: File, val archiveVersion: String) : UpdateDownload()
    data class Failed(val message: String) : UpdateDownload()
}

object Updater {
    private val http = okhttp3.OkHttpClient.Builder()
        .connectTimeout(15, TimeUnit.SECONDS)
        // a release APK is ~2 MB over LTE but GitHub can stall; generous
        .callTimeout(5, TimeUnit.MINUTES).build()

    private val _state = MutableStateFlow<UpdateDownload>(UpdateDownload.Idle)
    val state: StateFlow<UpdateDownload> = _state.asStateFlow()

    /** Download [url] and stage it for installation. State flow reports
     *  progress; on success the installer is NOT launched (caller does
     *  that once UI is in a good spot). */
    suspend fun download(context: Context, url: Uri, label: String) {
        withContext(Dispatchers.IO) {
        _state.value = UpdateDownload.Downloading(0, 0, 0)
        try {
            val dir = File(context.externalCacheDir ?: context.cacheDir, "apk").apply { mkdirs() }
            // one staged file per channel run; wipe any older staging
            dir.listFiles()?.forEach { it.delete() }
            val out = File(dir, "update.apk")
            val req = Request.Builder().url(url.toString())
                .header("User-Agent", "pidux-android").build()
            http.newCall(req).execute().use { resp ->
                if (!resp.isSuccessful) {
                    _state.value = UpdateDownload.Failed("github ${resp.code}")
                    return@withContext
                }
                val body = resp.body ?: error("empty body")
                val total = body.contentLength()
                body.byteStream().use { ins ->
                    out.outputStream().use { os ->
                        val buf = ByteArray(64 * 1024)
                        var done = 0L
                        while (true) {
                            val n = ins.read(buf)
                            if (n < 0) break
                            os.write(buf, 0, n)
                            done += n
                            val pct = if (total > 0) ((done * 100) / total).toInt() else 0
                            _state.value = UpdateDownload.Downloading(pct, done, total)
                        }
                    }
                }
            }
            // Sanity: parse the archive before handing it to the
            // installer — a truncated/corrupt download fails here with a
            // clean message instead of a scary installer error.
            val pi = context.packageManager.getPackageArchiveInfo(out.absolutePath, 0)
            val av = pi?.versionName ?: "?"
            val ac = pi?.let { p ->
                @Suppress("DEPRECATION")
                if (android.os.Build.VERSION.SDK_INT >= 28) p.longVersionCode
                else p.versionCode.toLong()
            } ?: -1L
            @Suppress("DEPRECATION")
            val cur = if (android.os.Build.VERSION.SDK_INT >= 28)
                context.packageManager.getPackageInfo(context.packageName, 0).longVersionCode
            else context.packageManager.getPackageInfo(context.packageName, 0).versionCode.toLong()
            if (ac <= 0) {
                out.delete()
                android.util.Log.w("pidux-updater", "archive parse failed (not an APK)")
                _state.value = UpdateDownload.Failed("downloaded file is not an APK")
                    return@withContext
            }
            if (ac < cur) {
                out.delete()
                _state.value = UpdateDownload.Failed("that build ($av) is older than installed")
                    return@withContext
            }
            _state.value = UpdateDownload.Ready(out, av)
        } catch (e: Exception) {
            android.util.Log.w("pidux-updater", "download failed", e)
            _state.value = UpdateDownload.Failed(
                // e.message alone was null on the exception that hid the
                // original bug (network on main thread) — the class name
                // is the only diagnostic in that case.
                e.message ?: e.toString())
        }
        }
    }

    fun reset() { _state.value = UpdateDownload.Idle }

    /** True when the OS will let us launch an install for this app. */
    fun canInstall(context: Context): Boolean =
        context.packageManager.canRequestPackageInstalls()

    /** Deep link to the exact system toggle that grants install rights. */
    fun installPermissionIntent(context: Context): Intent =
        Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
            Uri.parse("package:${context.packageName}"))

    /** Launch the system installer for a staged APK. Returns false if
     *  the OS would refuse (caller should route to [installPermissionIntent]). */
    fun install(context: Context, file: File): Boolean {
        if (!canInstall(context)) return false
        val uri = FileProvider.getUriForFile(
            context, "${context.packageName}.updater", file)
        val i = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(uri, "application/vnd.android.package-archive")
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        return runCatching { context.startActivity(i); true }.getOrDefault(false)
    }
}
