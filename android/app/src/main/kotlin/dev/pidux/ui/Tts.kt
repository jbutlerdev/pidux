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
/** LLM narration rewriter (daemon pi); null when unavailable. */
interface SpeechRewriter {
    suspend fun rewrite(text: String): String?
}

object Tts {
    /** Built-in narration instructions — mirrors the daemon's default in
     *  daemon/internal/api/tts.go, so "Restore default" shows the same text
     *  the server would use. Keeping it short is rule #1 for a reason: the
     *  first cut of this feature narrated longer than the original. */
    const val DEFAULT_REWRITE_PROMPT =
        "You convert one assistant chat reply into text that a text-to-speech " +
        "voice will read aloud to the user.\n\n" +
        "Rules:\n" +
        "- Be concise: aim for clearly shorter than the original. Drop greetings, " +
        "boilerplate, and anything that adds nothing when spoken aloud.\n" +
        "- Keep the same language as the reply.\n" +
        "- Plain conversational sentences only: no markdown, no bullet markers, " +
        "no headings, no tables, no emoji.\n" +
        "- Never read code verbatim. Briefly say what code, files, or commands do " +
        "instead, and spell paths and commands as words where short, or name what " +
        "they are where long.\n" +
        "- Read URLs by their site name (\"the pidux docs page\"), not character " +
        "by character.\n" +
        "- Preserve every substantive fact, decision and question.\n" +
        "- Do not add commentary, framing or your own opinions. Output only the " +
        "narration text."

    private val http = OkHttpClient.Builder()
        .connectTimeout(10, TimeUnit.SECONDS)
        .readTimeout(90, TimeUnit.SECONDS)
        .build()

    @Volatile private var player: MediaPlayer? = null

    /** The in-flight pre-warm job (if any). A speaker tap cancels it —
     *  background chunk requests must never queue ahead of the request
     *  the user is actually waiting on. */
    @Volatile var prefetchJob: kotlinx.coroutines.Job? = null

    /** cache key currently synthesising / playing (UI reads these) */
    val busy = androidx.compose.runtime.mutableStateOf<String?>(null)
    val playing = androidx.compose.runtime.mutableStateOf<String?>(null)

    fun key(url: String, text: String, speed: Float = 1f): String =
        MessageDigest.getInstance("SHA-256")
            .digest((url + "\u0000" + text + "\u0000" + speed).toByteArray())
            .joinToString("") { "%02x".format(it) }.take(32)

    /** Per-session filename tag so archiving can wipe a conversation's
     *  whole TTS footprint (audio + narration) in one prefix sweep. */
    private fun tag(sid: String?): String =
        sid?.let { MessageDigest.getInstance("SHA-256").digest(it.toByteArray())
            .joinToString("") { b -> "%02x".format(b) }.take(8) + "_" } ?: ""

    /** Cached narration text (the LLM rewrite), keyed per conversation +
     *  original message so tapping the same reply twice is instant —
     *  no second model call, and the audio key stays stable too. */
    private fun rwFile(ctx: Context, sid: String?, orig: String): File {
        val h = MessageDigest.getInstance("SHA-256")
            .digest((sid + "\u0000" + orig).toByteArray())
            .joinToString("") { "%02x".format(it) }.take(32)
        return File(ctx.cacheDir, "tts_rw_${tag(sid)}$h.txt")
    }

    /** Optionally rewrite [text] into natural spoken narration via the
     *  daemon's pi (Settings → Voice → LLM speech rewrite). The result is
     *  persisted per message, so repeat plays never re-pay the model.
     *  Falls back to the original text on any failure — the speaker must
     *  never depend on the model call succeeding. */
    suspend fun prepare(ctx: Context, cfg: PiduxRepo.TtsConfig, text: String,
                        rewriter: SpeechRewriter?, sid: String? = null): String {
        if (!cfg.rewrite || rewriter == null) return text
        val f = rwFile(ctx, sid, text)
        if (f.length() > 0) return f.readText().ifBlank { text }
        val out = try { rewriter.rewrite(text) } catch (e: Exception) { null } ?: return text
        runCatching { f.writeText(out) }
        return out
    }

    /** Drop every cached audio + narration file for one conversation
     *  (called when a session is archived). */
    fun clearSession(ctx: Context, sid: String) {
        val t = tag(sid)
        runCatching {
            ctx.cacheDir.listFiles()
                ?.filter { it.name.startsWith("tts_$t") || it.name.startsWith("tts_rw_$t") }
                ?.forEach { it.delete() }
        }
    }

    private fun cacheFile(ctx: Context, k: String) = File(ctx.cacheDir, "tts_$k.audio")

    /** Fetch (or reuse) the audio for [text]; returns the playable file.
     *  Long texts are synthesised in ≤180-char sentence chunks and stitched
     *  back into one wav: real-world engines routinely choke on oversized
     *  inputs (the lab Kokoro 500s beyond ~200 chars despite advertising a
     *  400-char chunker), and agent replies are routinely thousands. */
    suspend fun fetch(ctx: Context, cfg: PiduxRepo.TtsConfig, text: String, k: String,
                      sid: String? = null): File? {
        if (!cfg.usable || text.isBlank()) return null
        val f = File(ctx.cacheDir, "tts_${tag(sid)}$k.audio")
        if (f.length() > 0) return f
        return withContext(Dispatchers.IO) {
            val parts = splitForSpeech(text)
            val pieces = mutableListOf<Pair<ByteArray, ByteArray>>() // fmt, pcm
            for (p in parts) {
                var wav = requestWav(cfg, p)
                if (wav == null) {
                    // The server may be mid-recycle (it restarts itself on
                    // allocator pressure and every N requests) — give it a
                    // beat and try the chunk once more before giving up.
                    kotlinx.coroutines.delay(6_000)
                    wav = requestWav(cfg, p)
                }
                wav?.let { w -> wavPcm(w)?.let { pieces += it } ?: run { return@withContext null } }
                    ?: run {
                        Log.w("pidux-tts", "chunk failed (${parts.size} parts)")
                        return@withContext null
                    }
            }
            if (pieces.isEmpty()) return@withContext null
            val tmp = File(f.absolutePath + ".tmp")
            try {
                java.io.FileOutputStream(tmp).use { out -> writeWav(out, pieces[0].first, pieces.map { it.second }) }
                if (tmp.length() == 0L) { tmp.delete(); return@withContext null }
                tmp.renameTo(f)
                Log.d("pidux-tts", "synthesised ${f.length()} bytes (${pieces.size} chunks)")
                f
            } catch (e: Exception) {
                tmp.delete(); Log.w("pidux-tts", "stitch failed: ${e.message}"); null
            }
        }
    }

    private fun requestWav(cfg: PiduxRepo.TtsConfig, text: String): ByteArray? = try {
        val body = org.json.JSONObject()
            .put("model", "tts-1")
            .put("input", text)
            // wav: universally playable by MediaPlayer. mp3 here
            // means raw ADTS from libsndfile, which Android's
            // extractors handle unreliably — especially from an
            // extensionless cache file.
            .put("response_format", "wav")
            // Playback speed (Settings → Voice slider). Servers that
            // ignore the field simply speak at their default pace.
            .put("speed", cfg.speed.toDouble())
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
                Log.w("pidux-tts", "http ${resp.code} for ${text.take(40)}")
                null
            } else b.bytes()
        }
    } catch (e: Exception) {
        Log.w("pidux-tts", "fetch failed: ${e.message}")
        null
    }

    /** ≤[limit]-char pieces on sentence boundaries (words as fallback). */
    fun splitForSpeech(text: String, limit: Int = 180): List<String> {
        if (text.length <= limit) return listOf(text)
        val out = mutableListOf<String>()
        var cur = ""
        for (sentence in text.split(Regex("(?<=[.!?])\\s+"))) {
            var piece = sentence.trim()
            while (piece.length > limit) {
                if (cur.isNotEmpty()) { out += cur; cur = "" }
                var cut = piece.lastIndexOf(' ', limit)
                if (cut < limit / 3) cut = limit
                out += piece.take(cut).trim()
                piece = piece.drop(cut).trim()
            }
            if (piece.isBlank()) continue
            if (cur.isEmpty()) cur = piece
            else if (cur.length + piece.length + 1 <= limit) cur = "$cur $piece"
            else { out += cur; cur = piece }
            if (out.size >= 60) break // cap absurd inputs (~10k chars)
        }
        if (cur.isNotBlank()) out += cur
        return if (out.isEmpty()) listOf(text.take(limit)) else out
    }

    /** (fmt chunk bytes, pcm data) from a canonical RIFF wav; null if junk. */
    private fun wavPcm(b: ByteArray): Pair<ByteArray, ByteArray>? {
        if (b.size < 44 || String(b, 0, 4) != "RIFF" || String(b, 8, 4) != "WAVE") return null
        var i = 12
        var fmt: ByteArray? = null
        while (i + 8 <= b.size) {
            val id = String(b, i, 4)
            val len = (b[i + 4].toInt() and 0xff) or (b[i + 5].toInt() and 0xff shl 8) or
                (b[i + 6].toInt() and 0xff shl 16) or (b[i + 7].toInt() and 0xff shl 24)
            when {
                id == "fmt " && i + 8 + len <= b.size -> fmt = b.copyOfRange(i + 8, i + 8 + len)
                id == "data" -> {
                    val end = (i + 8 + len).coerceAtMost(b.size)
                    val pcm = b.copyOfRange(i + 8, end)
                    val fmtc = fmt ?: return null
                    return fmtc to pcm
                }
            }
            i += 8 + len + (len and 1)
        }
        return null
    }

    private fun writeWav(out: java.io.OutputStream, fmt: ByteArray, pcmParts: List<ByteArray>) {
        val pcmLen = pcmParts.sumOf { it.size }
        fun chars(s: String) = out.write(s.toByteArray(Charsets.ISO_8859_1))
        fun i32(v: Int) { out.write(v and 0xff); out.write(v shr 8 and 0xff); out.write(v shr 16 and 0xff); out.write(v shr 24 and 0xff) }
        chars("RIFF"); i32(36 + pcmLen); chars("WAVE")
        chars("fmt "); i32(fmt.size); out.write(fmt)
        chars("data"); i32(pcmLen)
        pcmParts.forEach { out.write(it) }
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
