package dev.pidux.repo

import android.content.Context
import androidx.datastore.preferences.core.edit
import dev.pidux.KEY_SERVERS
import dev.pidux.api.PiduxApi
import dev.pidux.api.ServerEvent
import dev.pidux.api.Session
import dev.pidux.dataStore
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.BufferOverflow
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener

/** One configured pidux daemon (upstream). */
@Serializable
data class ServerConfig(
    val id: String,
    val name: String = "",
    val baseUrl: String = "",
    val token: String = "",
    val enabled: Boolean = true,
) {
    val shortName: String get() = name.ifBlank {
        baseUrl.substringAfter("://").substringBefore('/')
    }.ifBlank { id.take(8) }

    val usable: Boolean get() = enabled && baseUrl.isNotBlank() && token.isNotBlank()
}

fun newServerConfig(
    baseUrl: String,
    token: String,
    name: String = "",
    existing: List<ServerConfig> = emptyList(),
): ServerConfig {
    var id = baseUrl.trim().ifBlank { "server-${System.currentTimeMillis()}" }
    if (existing.any { it.id == id }) id += "#" + System.currentTimeMillis()
    return ServerConfig(id = id, name = name, baseUrl = baseUrl.trim(), token = token.trim())
}

private val cfgJson = Json { ignoreUnknownKeys = true; encodeDefaults = true }

suspend fun persistServers(context: Context, list: List<ServerConfig>) {
    context.dataStore.edit { it[KEY_SERVERS] = cfgJson.encodeToString(ListSerializer(ServerConfig.serializer()), list) }
}

fun decodeServers(raw: String?): List<ServerConfig> =
    if (raw.isNullOrBlank()) emptyList()
    else runCatching { cfgJson.decodeFromString(ListSerializer(ServerConfig.serializer()), raw) }.getOrDefault(emptyList())

/**
 * Singleton realtime state, shared by all screens and the foreground service.
 * Holds one [ServerConn] per enabled upstream and merges their session lists,
 * previews and websocket events into single flows; every session/event carries
 * its `serverId` so the UI can filter or route API calls to the right daemon.
 */
object PiduxRepo {

    private val json = Json { ignoreUnknownKeys = true }
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO +
        kotlinx.coroutines.CoroutineExceptionHandler { _, t -> android.util.Log.w("PiduxRepo", t) })

    private val conns = java.util.concurrent.ConcurrentHashMap<String, ServerConn>()
    private var started = false

    private val _serverConfigs = MutableStateFlow<List<ServerConfig>>(emptyList())
    val serverConfigs: StateFlow<List<ServerConfig>> = _serverConfigs.asStateFlow()

    private val _connStates = MutableStateFlow<Map<String, Boolean>>(emptyMap())
    val connStates: StateFlow<Map<String, Boolean>> = _connStates.asStateFlow()

    private val _sessions = MutableStateFlow<List<Session>>(emptyList())
    val sessions: StateFlow<List<Session>> = _sessions.asStateFlow()

    private val _archived = MutableStateFlow<List<Session>>(emptyList())
    val archivedSessions: StateFlow<List<Session>> = _archived.asStateFlow()

    private val _connected = MutableStateFlow(false)
    val connected: StateFlow<Boolean> = _connected.asStateFlow()

    /** Raw realtime events from every upstream, tagged with serverId. */
    val events = MutableSharedFlow<ServerEvent>(extraBufferCapacity = 512, onBufferOverflow = BufferOverflow.DROP_OLDEST)

    /** session id -> last message preview (for notifications and list subtitles). */
    private val _previews = MutableStateFlow<Map<String, String>>(emptyMap())
    val previews: StateFlow<Map<String, String>> = _previews.asStateFlow()

    /** Called by the service to raise completion notifications. */
    var onAgentSettled: ((Session) -> Unit)? = null

    // --- app updates + markdown preference ---
    var updateChannel = "releases"
    private var updateChecked = false
    private val _updateInfo = MutableStateFlow<dev.pidux.update.UpdateInfo?>(null)
    val updateInfo: StateFlow<dev.pidux.update.UpdateInfo?> = _updateInfo.asStateFlow()
    private val _mdRender = MutableStateFlow(true)
    val mdRender: StateFlow<Boolean> = _mdRender.asStateFlow()

    suspend fun checkForUpdate(force: Boolean = false) {
        if (updateChecked && !force) return
        updateChecked = true
        _updateInfo.value = dev.pidux.update.UpdateCheck.check(updateChannel)
    }

    fun dismissUpdate() { _updateInfo.value = null }

    fun setMdDefault(on: Boolean) { _mdRender.value = on }

    // ---------------- server registry ----------------

    /** Apply the server list: create/destroy/reconcile one connection per enabled server. */
    fun configure(configs: List<ServerConfig>) {
        _serverConfigs.value = configs
        val wanted = configs.filter { it.usable }
        conns.keys.filter { k -> wanted.none { it.id == k } }
            .forEach { conns.remove(it)?.shutdown() }
        for (cfg in wanted) {
            val existing = conns[cfg.id]
            when {
                existing == null -> conns[cfg.id] = ServerConn(cfg).also { if (started) it.start() }
                existing.config.baseUrl != cfg.baseUrl || existing.config.token != cfg.token -> {
                    existing.shutdown()
                    conns[cfg.id] = ServerConn(cfg).also { if (started) it.start() }
                }
                else -> existing.config = cfg
            }
        }
        rebuild()
    }

    fun start() {
        started = true
        conns.values.forEach { it.start() }
    }

    fun stop() {
        started = false
        conns.values.forEach { it.shutdown() }
        rebuild()
    }

    /** Force liveness checks on every upstream (call on app resume / network change). */
    fun ensureConnected() {
        if (!started) { start(); return }
        conns.values.forEach { it.ensureConnected() }
    }

    /** REST client for one upstream (falls back to an unconfigured client). */
    fun apiFor(serverId: String): PiduxApi = conns[serverId]?.api ?: PiduxApi()

    suspend fun refreshAll() { conns.values.forEach { it.refreshSessions() } }

    private fun rebuild() {
        _sessions.value = conns.values.flatMap { it.sessions.value }
            .filter { !it.archived }.sortedByDescending { it.lastActiveAt }
        _archived.value = conns.values.flatMap { it.archived.value }
            .sortedByDescending { it.lastActiveAt }
        _previews.value = conns.values.flatMap { it.previews.value.entries }.associate { it.key to it.value }
        _connStates.value = conns.entries.associate { (k, c) -> k to c.connected.value }
        _connected.value = conns.values.any { it.connected.value }
    }

    // ---------------- per-upstream connection ----------------

    /** One daemon: REST client + websocket + that server's session lists. */
    class ServerConn(var config: ServerConfig) {

        val api = PiduxApi(config.baseUrl, config.token)

        internal val sessions = MutableStateFlow<List<Session>>(emptyList())
        internal val archived = MutableStateFlow<List<Session>>(emptyList())
        internal val previews = MutableStateFlow<Map<String, String>>(emptyMap())
        internal val connected = MutableStateFlow(false)

        private var ws: WebSocket? = null
        private var connectJob: kotlinx.coroutines.Job? = null
        private var refreshJob: kotlinx.coroutines.Job? = null
        private var generation = 0

        fun start() {
            api.baseUrl = config.baseUrl
            api.token = config.token
            connectJob?.cancel()
            val myGen = ++generation
            connectJob = scope.launch {
                while (isActive && myGen == generation) {
                    connectOnce(myGen)
                    delay(2000)
                }
            }
            refreshJob?.cancel()
            refreshJob = scope.launch {
                while (isActive && myGen == generation) {
                    refreshSessions()
                    delay(10_000)
                }
            }
        }

        fun shutdown() {
            generation++
            connectJob?.cancel()
            refreshJob?.cancel()
            ws?.cancel()
            ws = null
            connected.value = false
            sessions.value = emptyList()
            archived.value = emptyList()
            PiduxRepo.rebuild()
        }

        fun ensureConnected() {
            if (!connected.value) {
                start()
            } else {
                val w = ws
                if (w != null && !w.send("{\"type\":\"ping_probe\"}")) {
                    connected.value = false
                    start()
                } else {
                    scope.launch { refreshSessions() }
                }
            }
        }

        private fun connectOnce(myGen: Int) {
            val client = OkHttpClient.Builder()
                .pingInterval(10, java.util.concurrent.TimeUnit.SECONDS).build()
            val latch = java.util.concurrent.CountDownLatch(1)
            val request = Request.Builder().url(api.wsUrl()).build()
            val opened = java.util.concurrent.atomic.AtomicBoolean(false)
            val handle = client.newWebSocket(request, object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: Response) {
                    if (myGen != generation) { webSocket.cancel(); return }
                    opened.set(true)
                    ws = webSocket
                    connected.value = true
                    PiduxRepo.rebuild()
                    scope.launch { refreshSessions() }
                }

                override fun onMessage(webSocket: WebSocket, text: String) {
                    val ev = try {
                        json.decodeFromString<ServerEvent>(text)
                    } catch (_: Exception) {
                        return
                    }
                    try {
                        handle(ev)
                    } catch (e: Exception) {
                        // A malformed/unexpected event payload must never kill the app.
                        android.util.Log.w("pidux-repo", "ws event dropped: ${ev.type}", e)
                    }
                }

                override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                    connected.value = false
                    ws = null
                    client.dispatcher.executorService.shutdown()
                    PiduxRepo.rebuild()
                    latch.countDown()
                }

                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    connected.value = false
                    ws = null
                    client.dispatcher.executorService.shutdown()
                    PiduxRepo.rebuild()
                    latch.countDown()
                }
            })
            // watchdog: fail fast on stalled handshakes. Steady-state liveness
            // is covered by real heartbeats — OkHttp pings every 10s (client
            // detects half-open TCP and fails the call) and the daemon's own
            // 30s pings with 90s zombie eviction — so healthy sockets stay up
            // indefinitely. A 30-min rotation remains purely as a last resort
            // for the pathological case where OkHttp never reports the failure.
            scope.launch {
                var waited = 0L
                while (!opened.get() && waited < 12_000) { delay(500); waited += 500 }
                if (!opened.get()) {
                    runCatching { handle.cancel() }
                    latch.countDown()
                } else {
                    delay(30 * 60_000)
                    if (myGen == generation) {
                        runCatching { handle.cancel() }
                        latch.countDown()
                    }
                }
            }
            try {
                latch.await()
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
            }
        }

        private fun handle(ev: ServerEvent) {
            // Process synchronously on the websocket thread: preserves event order.
            when (ev.type) {
                "session" -> {
                    val s = (ev.data as? JsonObject)?.let {
                        json.decodeFromJsonElement(Session.serializer(), it)
                    }
                    if (s != null) upsert(s)
                }
                "status" -> {
                    val st = (ev.data as? JsonObject)?.get("status")?.jsonPrimitive?.contentOrNull
                    val id = ev.sessionId ?: return
                    sessions.value = sessions.value.map {
                        if (it.id == id) it.copy(status = st ?: it.status) else it
                    }
                }
                "message" -> {
                    val id = ev.sessionId ?: return
                    val entry = ev.data?.jsonObject
                    val role = entry?.get("message")?.jsonObject?.get("role")?.jsonPrimitive?.contentOrNull ?: ""
                    val text = extractText(entry)
                    if (role == "user" || role == "assistant") {
                        previews.value = previews.value + (id to text)
                    }
                    sessions.value = sessions.value.map {
                        if (it.id == id) it.copy(messageCount = it.messageCount + 1) else it
                    }
                }
                "agent_settled" -> {
                    val id = ev.sessionId ?: return
                    val s = sessions.value.find { it.id == id } ?: return
                    sessions.value = sessions.value.map {
                        if (it.id == id) it.copy(status = "idle", lastActiveAt = java.time.Instant.now().toString()) else it
                    }
                    runCatching { PiduxRepo.onAgentSettled?.invoke(s) }
                }
                else -> Unit
            }
            PiduxRepo.events.tryEmit(ev.copy(serverId = config.id))
            PiduxRepo.rebuild()
        }

        fun upsert(s: Session) {
            val tagged = s.copy(serverId = config.id)
            if (tagged.archived) {
                sessions.value = sessions.value.filterNot { it.id == tagged.id }
                val list = archived.value.toMutableList()
                val i = list.indexOfFirst { it.id == tagged.id }
                if (i >= 0) list[i] = tagged else list.add(0, tagged)
                archived.value = list.sortedByDescending { it.lastActiveAt }
            } else {
                archived.value = archived.value.filterNot { it.id == tagged.id }
                val list = sessions.value.toMutableList()
                val i = list.indexOfFirst { it.id == tagged.id }
                if (i >= 0) list[i] = tagged else list.add(0, tagged)
                sessions.value = list.sortedByDescending { it.lastActiveAt }
            }
            PiduxRepo.rebuild()
        }

        suspend fun refreshSessions() {
            try {
                val list = api.sessions()
                sessions.value = list.filter { !it.archived }
                    .map { it.copy(serverId = config.id) }
                    .sortedByDescending { it.lastActiveAt }
                try {
                    archived.value = api.sessionsArchived()
                        .map { it.copy(serverId = config.id) }
                        .sortedByDescending { it.lastActiveAt }
                } catch (_: Exception) {}
                val known = list.filter { it.messageCount > 0 }.take(12)
                val pv = previews.value.toMutableMap()
                for (s in known) if (!pv.containsKey(s.id)) {
                    try {
                        val msgs = api.messages(s.id, limit = 20)
                        msgs.lastOrNull { it.role == "user" || it.role == "assistant" }?.let { pv[s.id] = it.text }
                    } catch (_: Exception) {
                    }
                }
                previews.value = pv
            } catch (_: Exception) {
                connected.value = false
            }
            PiduxRepo.rebuild()
        }

        private fun extractText(entry: JsonObject?): String {
            val content = entry?.get("message")?.jsonObject?.get("content") ?: return ""
            return try {
                if (content is JsonArray) {
                    content.joinToString("\n") { el ->
                        val o = el.jsonObject
                        when (o["type"]?.jsonPrimitive?.contentOrNull) {
                            "text" -> o["text"]?.jsonPrimitive?.contentOrNull ?: ""
                            "toolCall", "toolUse" -> "⟨tool:${o["name"]?.jsonPrimitive?.contentOrNull ?: "?"}⟩"
                            "image" -> "⟨image⟩"
                            else -> ""
                        }
                    }
                } else content.jsonPrimitive.contentOrNull ?: ""
            } catch (_: Exception) {
                ""
            }
        }
    }
}
