package dev.pidux

import android.content.Context
import android.os.Build
import android.util.Log
import dev.pidux.KEY_SERVERS
import dev.pidux.dataStore
import dev.pidux.repo.PiduxRepo
import dev.pidux.repo.decodeServers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeoutOrNull
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject
import java.io.File
import java.io.PrintWriter
import java.io.StringWriter
import java.util.concurrent.TimeUnit

/**
 * Reports uncaught exceptions to every configured pidux daemon via
 * POST /api/v1/app-crash (so they surface in the daemon journal) and to a
 * local crash.log. Chains to the previous default handler afterwards, so the
 * process still terminates normally.
 */
object CrashReporter : Thread.UncaughtExceptionHandler {
    private const val TAG = "pidux-crash"
    private var previous: Thread.UncaughtExceptionHandler? = null

    fun install(context: Context) {
        previous = Thread.getDefaultUncaughtExceptionHandler()
        Thread.setDefaultUncaughtExceptionHandler(this)
        appContext = context.applicationContext
    }

    @Volatile
    private var appContext: Context? = null

    override fun uncaughtException(t: Thread, e: Throwable) {
        try {
            val sw = StringWriter()
            e.printStackTrace(PrintWriter(sw))
            val stack = sw.toString()

            // 1. local copy (survives even with no network)
            appContext?.let { ctx ->
                runCatching {
                    val f = File(ctx.filesDir, "crash.log")
                    if (f.length() > 1_000_000) f.delete() // bounded
                    f.appendText("\n=== ${System.currentTimeMillis()} thread=${t.name} ===\n$stack")
                }
            }

            // 2. upload to each usable configured server (best effort, short timeout).
            // Read servers straight from DataStore: this handler must work even when
            // the crash happens at startup, before PiduxRepo.configure() has run.
            val servers = try {
                runCatching {
                    appContext?.let { ctx ->
                        runBlocking {
                            withTimeoutOrNull(2000) {
                                decodeServers(ctx.dataStore.data.first()[KEY_SERVERS])
                            }
                        }
                    }
                }.getOrNull().orEmpty().ifEmpty { PiduxRepo.serverConfigs.value }
            } catch (_: Throwable) { PiduxRepo.serverConfigs.value }
            val body = JSONObject()
                .put("version", BuildConfig.VERSION_NAME)
                .put("version_code", BuildConfig.VERSION_CODE)
                .put("device", "${Build.MANUFACTURER} ${Build.MODEL} (SDK ${Build.VERSION.SDK_INT})")
                .put("thread", t.name)
                .put("stack", stack.take(400_000))
                .put("diagnostics", runCatching { PiduxRepo.diagDump() }.getOrDefault("").take(20_000))
                .toString()
            val client = OkHttpClient.Builder()
                .protocols(listOf(okhttp3.Protocol.HTTP_1_1))
                .connectTimeout(4, TimeUnit.SECONDS)
                .writeTimeout(6, TimeUnit.SECONDS)
                .readTimeout(6, TimeUnit.SECONDS)
                .build()
            val seen = HashSet<String>()
            for (s in servers) {
                if (!s.usable) continue
                val base = s.baseUrl.trimEnd('/')
                if (!seen.add(base)) continue
                runCatching {
                    val rb = Request.Builder()
                        .url("$base/api/v1/app-crash")
                        .header("Authorization", "Bearer ${s.token}")
                    if (s.cfClientId.isNotBlank() && s.cfClientSecret.isNotBlank()) {
                        rb.header("CF-Access-Client-Id", s.cfClientId)
                        rb.header("CF-Access-Client-Secret", s.cfClientSecret)
                    }
                    val req = rb
                        .post(body.toRequestBody("application/json; charset=utf-8".toMediaType()))
                        .build()
                    client.newCall(req).execute().use { /* status irrelevant; best effort */ }
                }
            }
            Log.e(TAG, "uncaught exception on ${t.name}", e)
        } catch (_: Throwable) {
            // never let reporting stop the process from dying properly
        } finally {
            previous?.uncaughtException(t, e)
        }
    }
}
