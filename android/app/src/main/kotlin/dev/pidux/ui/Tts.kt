package dev.pidux.ui

import android.content.Context
import android.media.MediaPlayer
import android.util.Log
import dev.pidux.repo.PiduxRepo
import java.io.File
import java.security.MessageDigest
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.util.concurrent.TimeUnit

/**
 * Text-to-speech against a user-configured endpoint (Settings → Voice).
 * The contract is the OpenAI-style one most self-hosted engines mirror:
 * POST {url} with {"input": text} (+ bearer token) returning raw audio
 * bytes. Responses are cached in cacheDir keyed by sha256(url+text), so
 * replays are instant and "pre-fetch replies" makes the speaker icon
 * effectively instant.
 */
object Tts {
    private val http = OkHttpClient.Builder()
        .connectTimeout(10, TimeUnit.SECONDS)
        .readTimeout(90, TimeUnit.SECONDS)
        .build()

    @Volatile private var player: MediaPlayer? = null

    /** cache key currently synthesising / playing (UI reads these) */
    val busy = androidx.compose.runtime.mutableStateOf<String?>(null)
    val playing = androidx.compose.runtime.mutableStateOf<String?>(null)

    fun key(url: String, text: String): String =
        MessageDigest.getInstance("SHA-256")
            .digest((url + "\u0000" + text).toByteArray())
            .joinToString("") { "%02x".format(it) }.take(32)

    private fun cacheFile(ctx: Context, k: String) = File(ctx.cacheDir, "tts_$k.audio")

    /** Fetch (or reuse) the audio for [text]; returns the playable file. */
    suspend fun fetch(ctx: Context, cfg: PiduxRepo.TtsConfig, text: String, k: String): File? {
        if (!cfg.usable || text.isBlank()) return null
        val f = cacheFile(ctx, k)
        if (f.length() > 0) return f
        return withContext(Dispatchers.IO) {
            try {
                val body = org.json.JSONObject()
                    .put("model", "tts-1")
                    .put("input", text)
                    // wav: universally playable by MediaPlayer. mp3 here
                    // means raw ADTS from libsndfile, which Android's
                    // extractors handle unreliably — especially from an
                    // extensionless cache file.
                    .put("response_format", "wav")
                    // Only send voice if configured — many self-hosted
                    // servers (incl. lab Kokoro) 400 on unknown voices.
                    .apply { if (cfg.voice.isNotBlank()) put("voice", cfg.voice) }
                    .toString()
                val req = Request.Builder().url(cfg.url)
                    .header("Content-Type", "application/json")
                    .apply { if (cfg.token.isNotBlank()) header("Authorization", "Bearer ${cfg.token}") }
                    .post(body.toRequestBody("application/json".toMediaType()))
                    .build()
                http.newCall(req).execute().use { resp ->
                    val b = resp.body
                    if (!resp.isSuccessful || b == null) {
                        Log.w("pidux-tts", "http ${resp.code}")
                        return@use null
                    }
                    val tmp = File(f.absolutePath + ".tmp")
                    b.byteStream().use { src ->
                        java.io.FileOutputStream(tmp).use { out -> src.copyTo(out) }
                    }
                    if (tmp.length() == 0L) { tmp.delete(); return@use null }
                    tmp.renameTo(f)
                    Log.d("pidux-tts", "synthesised ${f.length()} bytes")
                    f
                }
            } catch (e: Exception) {
                Log.w("pidux-tts", "fetch failed: ${e.message}")
                null
            }
        }
    }

    fun play(k: String, f: File): Boolean {
        stop()
        return try {
            player = MediaPlayer().apply {
                setAudioAttributes(
                    android.media.AudioAttributes.Builder()
                        .setUsage(android.media.AudioAttributes.USAGE_MEDIA)
                        .setContentType(android.media.AudioAttributes.CONTENT_TYPE_SPEECH)
                        .build()
                )
                setDataSource(f.absolutePath)
                setOnCompletionListener { if (playing.value == k) playing.value = null }
                setOnErrorListener { _, what, extra ->
                    Log.w("pidux-tts", "player error $what/$extra")
                    f.delete() // poison cache — next tap re-fetches
                    playing.value = null
                    true
                }
                prepare()
                start()
            }
            playing.value = k
            true
        } catch (e: Exception) {
            Log.w("pidux-tts", "play failed: ${e.message}")
            f.delete()
            player?.release(); player = null; playing.value = null
            false
        }
    }

    fun stop() {
        player?.release()
        player = null
        playing.value = null
    }

    /** Markdown → speakable prose: drop code, keep the human text. */
    fun plain(md: String): String {
        var t = md
        t = t.replace(Regex("```[\\s\\S]*?```"), " ")      // fenced code
        t = t.replace(Regex("`([^`]*)`"), "$1")              // inline code
        t = t.replace(Regex("\\[([^\\]]*)\\]\\([^)]*\\)"), "$1") // links → label
        t = t.replace(Regex("(?m)^\\s{0,3}#{1,6}\\s*"), "")  // heading marks
        t = t.replace(Regex("(?m)^\\s*[-*+]\\s"), "")        // bullet marks
        t = t.replace(Regex("(?m)^\\s*\\|.*\\|\\s*$"), " ")  // table rows
        t = t.replace(Regex("(?m)^\\s*\\|?[-: |]+\\|?\\s*$"), " ") // table rules
        t = t.replace(Regex("[*_]{1,3}"), "")                // emphasis runs
        t = t.replace(Regex("(?m)^\\s*>+\\s?"), "")          // quote marks
        return t.replace(Regex("\\s{2,}"), " ").trim()
    }
}
