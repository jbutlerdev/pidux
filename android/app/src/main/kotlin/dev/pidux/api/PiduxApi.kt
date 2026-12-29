package dev.pidux.api

import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.builtins.serializer
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.util.concurrent.TimeUnit

class PiduxApi(
    var baseUrl: String = "",
    var token: String = "",
    /** Cloudflare Access service-token credentials (optional). Sent on every
     *  REST + websocket request so Access lets the request through; without
     *  them a browser login would be required and the app would get a 302. */
    var cfClientId: String = "",
    var cfClientSecret: String = "",
) {

    val json = Json { ignoreUnknownKeys = true; encodeDefaults = true }
    private val JSON = "application/json; charset=utf-8".toMediaType()

    private val http by lazy {
        OkHttpClient.Builder()
            // NPM/nginx speaks HTTP/2 on :443 and RST_STREAMs every live h2
            // stream with INTERNAL_ERROR on each worker reload (cert jobs,
            // upstream re-point). The daemon is plain HTTP/1.1 — pinning h1
            // removes the whole reset class; reconnect logic covers reload blips.
            .protocols(listOf(okhttp3.Protocol.HTTP_1_1))
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(30, TimeUnit.SECONDS)
            .pingInterval(20, TimeUnit.SECONDS)
            .callTimeout(20, TimeUnit.SECONDS)
            // Idempotent traffic MUST retry: after a daemon restart every
            // pooled keep-alive socket is dead, and with retry off the app
            // returned "unexpected end of stream" until process death.
            .retryOnConnectionFailure(true)
            .build()
    }

    // Side-effecting POSTs (prompt, create, component actions, update
    // apply…) ride this one: a replay could run a prompt twice. A false
    // failure here is strictly better than a double fire.
    private val once by lazy {
        http.newBuilder().retryOnConnectionFailure(false).build()
    }

    // Slash commands can block server-side for minutes: /compact runs an LLM
    // summarisation, /clone copies the transcript, and extension commands may
    // wait on an operator dialog. Same client, but no 20s call cap.
    private val longHttp by lazy {
        http.newBuilder().callTimeout(6, TimeUnit.MINUTES).readTimeout(6, TimeUnit.MINUTES).build()
    }

    /** Long-call twin of [once]: slow POSTs must not replay either. */
    private val longOnce by lazy {
        longHttp.newBuilder().retryOnConnectionFailure(false).build()
    }

    val isConfigured: Boolean get() = baseUrl.isNotBlank() && token.isNotBlank()

    private fun base(): String {
        var b = baseUrl.trim()
        if (!b.startsWith("http://") && !b.startsWith("https://")) b = "http://$b"
        return b.trimEnd('/')
    }

    fun wsUrl(): String = base().replaceFirst("http", "ws") + "/ws?token=$token"

    val hasCloudflareAccess: Boolean get() = cfClientId.isNotBlank() && cfClientSecret.isNotBlank()

    /** Attach Cloudflare Access service-token headers (if configured) to a request being built. */
    fun withAccess(rb: Request.Builder): Request.Builder {
        if (hasCloudflareAccess) {
            rb.header("CF-Access-Client-Id", cfClientId.trim())
            rb.header("CF-Access-Client-Secret", cfClientSecret.trim())
        }
        return rb
    }

    private suspend fun <T> call(block: () -> T): T = withContext(Dispatchers.IO) { block() }

    private fun req(path: String, body: String? = null, method: String? = null): Request {
        val rb = Request.Builder()
            .url(base() + path)
            .header("Authorization", "Bearer $token")
            // Which build is calling — visible in the daemon access log,
            // so "did the phone actually get the new APK?" is answerable
            // without SSHing into the phone.
            .header("User-Agent", "pidux-android/${dev.pidux.BuildConfig.VERSION_NAME}")
        withAccess(rb)
        when {
            body != null && method != null -> rb.method(method, body.toRequestBody(JSON))
            body != null -> rb.post(body.toRequestBody(JSON))
            method != null -> rb.method(method, null)
            else -> rb.get()
        }
        return rb.build()
    }

    private fun execute(request: Request, client: OkHttpClient = http): String {
        client.newCall(request).execute().use { resp ->
            val text = resp.body?.string() ?: ""
            if (!resp.isSuccessful) error(text.ifBlank { "HTTP ${resp.code}" })
            return text
        }
    }

    suspend fun sessions(): List<Session> = call {
        json.decodeFromString<List<Session>>(execute(req("/api/sessions")))
    }

    suspend fun session(id: String): Session = call {
        json.decodeFromString<Session>(execute(req("/api/sessions/$id")))
    }

    suspend fun messages(id: String, limit: Int = 100, before: Long = 0, after: Long = 0): List<ChatMessage> = call {
        var q = "/api/sessions/$id/messages?limit=$limit"
        if (before > 0) q += "&before=$before"
        if (after > 0) q += "&after=$after"
        json.decodeFromString<List<ChatMessage>>(execute(req(q)))
    }

    private fun js(s: String) = json.encodeToString(String.serializer(), s)

    suspend fun createSession(cwd: String, name: String?, model: String?, prompt: String?): Session = call {
        val body = buildString {
            append("{")
            append("\"cwd\":${js(cwd)}")
            name?.let { if (it.isNotBlank()) append(",\"name\":${js(it)}") }
            model?.let { if (it.isNotBlank()) append(",\"model\":${js(it)}") }
            prompt?.let { if (it.isNotBlank()) append(",\"prompt\":${js(it)}") }
            append("}")
        }
        json.decodeFromString<Session>(execute(req("/api/sessions", body), once))
    }

    /** One base64 vision attachment travelling with a prompt. */
    data class PromptImage(val mime: String, val dataBase64: String)

    /** One arbitrary file attachment; the daemon writes it into the
     *  session's working directory and the agent reads it with its tools. */
    data class PromptFile(val name: String, val dataBase64: String)

    suspend fun sendPrompt(
        id: String,
        text: String,
        deliverAs: String? = null,
        images: List<PromptImage> = emptyList(),
        files: List<PromptFile> = emptyList(),
    ): String = call {
        val body = buildString {
            append("{\"text\":").append(js(text))
            if (deliverAs != null) append(",\"deliverAs\":").append(js(deliverAs))
            if (images.isNotEmpty()) {
                append(",\"images\":[")
                images.forEachIndexed { i, im ->
                    if (i > 0) append(",")
                    // base64 is [A-Za-z0-9+/=] only — safe to splice raw
                    append("{\"type\":\"image\",\"data\":\"").append(im.dataBase64)
                    append("\",\"mimeType\":\"").append(im.mime).append("\"}")
                }
                append("]")
            }
            if (files.isNotEmpty()) {
                append(",\"files\":[")
                files.forEachIndexed { i, f ->
                    if (i > 0) append(",")
                    append("{\"name\":").append(js(f.name))
                        .append(",\"data\":\"").append(f.dataBase64).append("\"}")
                }
                append("]")
            }
            append("}")
        }
        // Slash commands block until the command completes (minutes for
        // /compact, longer if an extension waits on a dialog). Attachment
        // prompts upload megabytes — they get the long client too.
        val slow = text.trimStart().startsWith("/") || images.isNotEmpty() || files.isNotEmpty()
        execute(req("/api/sessions/$id/prompt", body), if (slow) longOnce else once)
    }

    /** Fetch an attachment blob (daemon-extracted image) by its /api/... url. */
    suspend fun attachmentBytes(path: String): ByteArray = call {
        val rb = Request.Builder()
            .url(base() + path)
            .header("Authorization", "Bearer $token")
            // Which build is calling — visible in the daemon access log,
            // so "did the phone actually get the new APK?" is answerable
            // without SSHing into the phone.
            .header("User-Agent", "pidux-android/${dev.pidux.BuildConfig.VERSION_NAME}")
        withAccess(rb)
        http.newCall(rb.build()).execute().use { resp ->
            if (!resp.isSuccessful) error("HTTP ${resp.code}")
            resp.body?.bytes() ?: ByteArray(0)
        }
    }

    /** Slash commands available in a session: pi's extension commands, prompt
     *  templates, and skills, plus daemon-mapped built-ins for hosted sessions. */
    suspend fun commands(id: String, refresh: Boolean = false): List<SlashCommand> = call {
        val q = if (refresh) "?refresh=1" else ""
        json.decodeFromString<CommandsResponse>(execute(req("/api/sessions/$id/commands$q"))).commands
    }

    /** Context-window usage (pi's own estimate) + session token/cost totals. */
    suspend fun sessionStats(id: String): SessionStats = call {
        json.decodeFromString<SessionStats>(execute(req("/api/sessions/$id/stats")))
    }

    /** Models pi has configured for this session (catalogue + scoped set). */
    suspend fun sessionModels(id: String): ModelsResponse = call {
        json.decodeFromString<ModelsResponse>(execute(req("/api/sessions/$id/models")))
    }

    /** Switch the session's model (pi validates existence and auth). */
    suspend fun setModel(id: String, provider: String, modelId: String) = call {
        execute(req("/api/sessions/$id/model",
            "{\"provider\":${js(provider)},\"modelId\":${js(modelId)}}"))
        Unit
    }

    /** Answer a blocked ctx.ui dialog (extension_ui_request) on a hosted session. */
    suspend fun uiRespond(id: String, dialogId: String, value: String? = null,
                          confirmed: Boolean? = null, cancelled: Boolean = false) = call {
        val parts = buildList {
            add("\"id\":${js(dialogId)}")
            if (value != null) add("\"value\":${js(value)}")
            if (confirmed != null) add("\"confirmed\":$confirmed")
            if (cancelled) add("\"cancelled\":true")
        }
        execute(req("/api/sessions/$id/ui", "{" + parts.joinToString(",") + "}"), once)
        Unit
    }

    suspend fun abort(id: String) = call { execute(req("/api/sessions/$id/abort", "{}")) ; Unit }

    // Take a terminal-owned (attached) session over into daemon ownership.
    suspend fun convertSession(id: String) = call { execute(req("/api/sessions/$id/convert", "{}")) ; Unit }

    // ── Server-side TTS ────────────────────────────────────────────────────
    //
    // The daemon owns the speech pipeline (upstream URL/token, chunking,
    // wav stitching, disk cache, prefetch worker). The app only asks for
    // audio and plays it — which is what makes TTS identical on every
    // device and survive reinstalls.

    /** Synthesise [text] (raw markdown; the daemon strips + narrates).
     *  Returns wav bytes, or null when unconfigured/failed. Synthesis can
     *  take a while cold — longHttp. */
    suspend fun ttsSpeak(text: String, speed: Float? = null): ByteArray? = call {
        try {
            val body = buildString {
                append("{\"text\":").append(js(text))
                if (speed != null) append(",\"speed\":").append(speed)
                append("}")
            }
            val req = Request.Builder().url("$baseUrl/api/tts/speak")
                .header("Content-Type", "application/json")
                .apply { if (token.isNotBlank()) header("Authorization", "Bearer $token") }
                .apply { if (cfClientId.isNotBlank()) header("CF-Access-Client-Id", cfClientId) }
                .apply { if (cfClientSecret.isNotBlank()) header("CF-Access-Client-Secret", cfClientSecret) }
                .post(body.toRequestBody(JSON))
                .build()
            longHttp.newCall(req).execute().use { resp ->
                if (!resp.isSuccessful) null else resp.body?.bytes()
            }
        } catch (e: Exception) {
            null
        }
    }

    /** Read the daemon's TTS config (token never comes back — tokenSet does). */
    suspend fun ttsConfig(): TtsServerCfg? = call {
        runCatching { json.decodeFromString(TtsServerCfg.serializer(), execute(req("/api/tts/config"))) }.getOrNull()
    }

    /** Partial update of the daemon's TTS config; null fields are left alone,
     *  and a null/blank token keeps the stored upstream token. */
    suspend fun ttsConfigSet(c: TtsServerCfg): Boolean = call {
        try {
            // Send exactly the fields the caller set; absent = unchanged.
            val parts = mutableListOf<String>()
            c.enabled?.let { parts += "\"enabled\":" + it }
            c.url?.let { parts += "\"url\":" + js(it) }
            if (!c.token.isNullOrBlank()) parts += "\"token\":" + js(c.token)
            c.voice?.let { parts += "\"voice\":" + js(it) }
            c.speed?.let { parts += "\"speed\":" + it }
            c.rewrite?.let { parts += "\"rewrite\":" + it }
            c.rewritePrompt?.let { parts += "\"rewritePrompt\":" + js(it) }
            c.prefetch?.let { parts += "\"prefetch\":" + it }
            c.cacheCount?.let { parts += "\"cacheCount\":" + it }
            c.voiceProvider?.let { parts += "\"voiceProvider\":" + js(it) }
            c.voiceModel?.let { parts += "\"voiceModel\":" + js(it) }
            execute(req("/api/tts/config", parts.joinToString(",", "{", "}")), once)
            true
        } catch (e: Exception) {
            false
        }
    }

    /** The daemon's subagent model mapping: profile name -> "provider/model",
     *  and agent kind (scout/reviewer/researcher) -> profile name. */
    suspend fun subagentConfig(): SubagentCfg? = call {
        runCatching { json.decodeFromString(SubagentCfg.serializer(), execute(req("/api/subagents/config"))) }.getOrNull()
    }

    /** Partial update of the mapping, merged per key by the daemon: a key
     *  present with a value replaces it, "" deletes it, absent keys are left
     *  alone. Returns the full stored config on success. */
    suspend fun subagentConfigSet(
        profiles: Map<String, String> = emptyMap(),
        agents: Map<String, String> = emptyMap(),
    ): SubagentCfg? = call {
        try {
            val parts = mutableListOf<String>()
            if (profiles.isNotEmpty()) parts += "\"profiles\":" + profiles.entries.joinToString(",", "{", "}") { (k, v) -> js(k) + ":" + js(v) }
            if (agents.isNotEmpty()) parts += "\"agents\":" + agents.entries.joinToString(",", "{", "}") { (k, v) -> js(k) + ":" + js(v) }
            json.decodeFromString(SubagentCfg.serializer(),
                execute(req("/api/subagents/config", parts.joinToString(",", "{", "}"), method = "PUT")))
        } catch (e: Exception) {
            null
        }
    }

    /** Ask the daemon's pi to rewrite [text] into natural spoken narration.
     *  Blocks on a model call (tens of seconds) — long client. [prompt]
     *  overrides the daemon's narration instructions when non-blank.
     *  Null on any failure; callers fall back to speaking the original. */
    suspend fun ttsRewrite(text: String, prompt: String? = null): String? = call {
        try {
            val body = buildString {
                append("{\"text\":").append(js(text))
                if (!prompt.isNullOrBlank()) append(",\"prompt\":").append(js(prompt))
                append("}")
            }
            val out = execute(req("/api/tts/rewrite", body), longHttp)
            json.decodeFromString(RewriteResp.serializer(), out).rewritten
                .ifBlank { null }
        } catch (e: Exception) {
            null
        }
    }

    /** Latest declarative UI trees published for the session (extension
     * components + daemon-rendered ones like the cron list). */
    suspend fun components(id: String): List<UIComponent> = call {
        json.decodeFromString<ComponentsResponse>(execute(req("/api/sessions/$id/components"))).components
    }

    /** Press a button on a component; the daemon routes the action to the
     * component's owner (daemon subsystem or the publishing extension). */
    suspend fun componentAction(id: String, componentId: String, action: String, value: String) = call {
        execute(req("/api/sessions/$id/component_action",
            "{\"id\":${js(componentId)},\"action\":${js(action)},\"value\":${js(value)}}"), once)
        Unit
    }

    suspend fun archive(id: String, archived: Boolean): Session = call {
        json.decodeFromString<Session>(execute(req("/api/sessions/$id/archive", "{\"archived\":$archived}")))
    }

    suspend fun bulkArchive(ids: List<String>, archived: Boolean): Int = call {
        val body = "{\"archived\":$archived,\"ids\":[${ids.joinToString(","){ "\"" + it + "\"" }}]}"
        val r = json.decodeFromString<kotlinx.serialization.json.JsonObject>(execute(req("/api/sessions/archive", body)))
        r["count"]?.toString()?.toIntOrNull() ?: 0
    }

    suspend fun sessionsArchived(): List<Session> = call {
        json.decodeFromString<List<Session>>(execute(req("/api/sessions?archived=1")))
    }

    suspend fun renameSession(id: String, name: String): Session = call {
        json.decodeFromString<Session>(execute(req("/api/sessions/$id/name", "{\"name\":${js(name)}}")))
    }

    suspend fun generateName(id: String): Session = call {
        json.decodeFromString<Session>(execute(req("/api/sessions/$id/name", "{\"generate\":true}"), once))
    }

    suspend fun deleteSession(id: String, purge: Boolean = false) = call {
        execute(req("/api/sessions/$id${if (purge) "?purge=true" else ""}", method = "DELETE"))
        Unit
    }

    suspend fun mkdir(path: String): String = call {
        val body = "{\"path\":${js(path)}}"
        json.decodeFromString<kotlinx.serialization.json.JsonObject>(execute(req("/api/dirs", body)))["path"]
            ?.toString()?.trim('"') ?: path
    }

    suspend fun listDirs(path: String): DirsResponse = call {
        json.decodeFromString<DirsResponse>(execute(req("/api/fs/dirs?path=$path")))
    }

    suspend fun health(): Boolean = try {
        call { execute(Request.Builder().url(base() + "/api/health").build()) ; true }
    } catch (_: Exception) {
        false
    }

    /** The daemon's self-update state (running version vs latest release,
     *  or vs the rolling `main` prerelease when channel="main"). */
    // ── file editing (docs/BACKLOG.md 5) ───────────────────────────────
    suspend fun fsRead(id: String, path: String): FsFile = call {
        json.decodeFromString<FsFile>(
            execute(req("/api/sessions/$id/file?path=" + java.net.URLEncoder.encode(path, "UTF-8"))))
    }

    suspend fun fsList(id: String, dir: String): FsListResp = call {
        json.decodeFromString<FsListResp>(
            execute(req("/api/sessions/$id/files?path=" + java.net.URLEncoder.encode(dir, "UTF-8"))))
    }

    /** Returns null on success, or the current server hash on conflict. */
    suspend fun fsWrite(id: String, path: String, content: String, baseHash: String): String? = call {
        val body = json.encodeToString(FsWriteReq.serializer(), FsWriteReq(path, content, baseHash))
        try {
            execute(req("/api/sessions/$id/file", body))
            null
        } catch (e: IllegalStateException) {
            val m = e.message.orEmpty()
            if (m.contains("\"error\":\"conflict\""))
                json.decodeFromString<ConflictResp>(m).hash
            else throw e
        }
    }

    suspend fun updateStatus(refresh: Boolean = false, channel: String = "releases"): DaemonUpdateStatus = call {
        val parts = mutableListOf<String>()
        if (refresh) parts += "refresh=1"
        if (channel == "main") parts += "channel=main"
        val q = if (parts.isEmpty()) "" else "?" + parts.joinToString("&")
        json.decodeFromString<DaemonUpdateStatus>(execute(req("/api/update/status$q")))
    }

    /** Ask the daemon to install the latest release (or the rolling main
     *  build when channel="main") and restart itself. */
    suspend fun updateApply(version: String, channel: String = "releases") = call {
        execute(req("/api/update/apply",
            "{\"version\":${js(version)},\"channel\":${js(channel)}}"), once)
        Unit
    }
}

/** Daemon subagent model mapping (GET/PUT /api/subagents/config): profile
 *  name -> "provider/model", and agent kind -> profile name. */
@Serializable
data class SubagentCfg(
    val profiles: Map<String, String> = emptyMap(),
    val agents: Map<String, String> = emptyMap(),
)

/** Daemon TTS config (GET/PUT /api/tts/config). Token is write-only: GET
 *  reports tokenSet; PUT with a blank/absent token keeps the stored one.
 *  Null fields on PUT mean "leave unchanged". */
@Serializable
data class TtsServerCfg(
    val enabled: Boolean? = null,
    val url: String? = null,
    val token: String? = null,
    val tokenSet: Boolean? = null,
    val voice: String? = null,
    val speed: Double? = null,
    val rewrite: Boolean? = null,
    val rewritePrompt: String? = null,
    val prefetch: Boolean? = null,
    val cacheCount: Int? = null,
    /** Model used while a voice call is live (CallScreen switches the
     *  session to it and restores the previous one on hang-up). A faster
     *  model keeps call latency conversational. Blank = keep current. */
    val voiceProvider: String? = null,
    val voiceModel: String? = null,
)

@Serializable
private data class RewriteResp(val rewritten: String = "")
