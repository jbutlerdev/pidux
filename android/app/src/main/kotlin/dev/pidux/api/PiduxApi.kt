package dev.pidux.api

import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.builtins.serializer
import kotlinx.serialization.json.Json
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import java.io.IOException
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
            .connectionPool(okhttp3.ConnectionPool(5, 20, TimeUnit.SECONDS))
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(30, TimeUnit.SECONDS)
            .pingInterval(20, TimeUnit.SECONDS)
            .callTimeout(20, TimeUnit.SECONDS)
            // never silently replay non-idempotent POSTs (prompt/create)
            .retryOnConnectionFailure(false)
            .build()
    }

    // Slash commands can block server-side for minutes: /compact runs an LLM
    // summarisation, /clone copies the transcript, and extension commands may
    // wait on an operator dialog. Same client, but no 20s call cap.
    private val longHttp by lazy {
        http.newBuilder().callTimeout(6, TimeUnit.MINUTES).readTimeout(6, TimeUnit.MINUTES).build()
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
        withAccess(rb)
        when {
            body != null -> rb.post(body.toRequestBody(JSON))
            method != null -> rb.method(method, null)
            else -> rb.get()
        }
        return rb.build()
    }

    // nginx recycles keep-alive sockets (worker reloads, cert jobs) at any
    // moment; OkHttp can pick a just-closed pooled connection and surface a
    // bare "unexpected end of stream" / "Connection reset". Those failures
    // happen before the server ever saw the request, so replaying is safe —
    // for GETs certainly, for POSTs near-certainly (the write died into a
    // closed socket). One replay, 300 ms apart.
    private fun isStaleConnection(e: Exception): Boolean {
        val m = generateSequence<Throwable>(e) { it.cause }
            .joinToString(" ") { it.message ?: it.javaClass.simpleName }
        return listOf(
            "unexpected end of stream", "Connection reset", "Broken pipe",
            "stream was reset", "SocketTimeoutException", "EOF reached",
        ).any { m.contains(it, ignoreCase = true) }
    }

    private fun execute(request: Request, client: OkHttpClient = http): String {
        var attempt = 0
        while (true) {
            try {
                client.newCall(request).execute().use { resp ->
                    val text = resp.body?.string() ?: ""
                    if (!resp.isSuccessful) error(text.ifBlank { "HTTP ${resp.code}" })
                    return text
                }
            } catch (e: IllegalStateException) {
                throw e // from error() — real HTTP status, not transport
            } catch (e: IOException) {
                attempt++
                val idempotent = request.method.equals("GET", ignoreCase = true) ||
                    request.method.equals("DELETE", ignoreCase = true)
                if (attempt > (if (idempotent) 2 else 1) || !isStaleConnection(e)) throw e
                Thread.sleep(300)
            }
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
        json.decodeFromString<Session>(execute(req("/api/sessions", body)))
    }

    suspend fun sendPrompt(id: String, text: String, deliverAs: String? = null): String = call {
        var body = "{\"text\":${js(text)}}"
        if (deliverAs != null) {
            body = "{\"text\":${js(text)},\"deliverAs\":${js(deliverAs)}}"
        }
        // Slash commands block until the command completes (minutes for
        // /compact, longer if an extension waits on a dialog).
        execute(req("/api/sessions/$id/prompt", body), if (text.trimStart().startsWith("/")) longHttp else http)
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
        execute(req("/api/sessions/$id/ui", "{" + parts.joinToString(",") + "}"))
        Unit
    }

    suspend fun abort(id: String) = call { execute(req("/api/sessions/$id/abort", "{}")) ; Unit }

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
        json.decodeFromString<Session>(execute(req("/api/sessions/$id/name", "{\"generate\":true}")))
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

    /** The daemon's self-update state (running version vs latest release). */
    suspend fun updateStatus(refresh: Boolean = false): DaemonUpdateStatus = call {
        val q = if (refresh) "?refresh=1" else ""
        json.decodeFromString<DaemonUpdateStatus>(execute(req("/api/update/status$q")))
    }

    /** Ask the daemon to install the latest release and restart itself. */
    suspend fun updateApply(version: String) = call {
        execute(req("/api/update/apply", "{\"version\":${js(version)}}"))
        Unit
    }
}
