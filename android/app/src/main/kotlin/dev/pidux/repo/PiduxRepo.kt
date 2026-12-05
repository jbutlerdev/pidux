package dev.pidux.repo

import android.content.Context
import dev.pidux.api.ChatMessage
import dev.pidux.api.PiduxApi
import dev.pidux.api.ServerEvent
import dev.pidux.api.Session
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.BufferOverflow
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asSharedFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.contentOrNull
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener

/** Singleton realtime state, shared by all screens and the foreground service. */
object PiduxRepo {

    val api = PiduxApi()
    private val json = Json { ignoreUnknownKeys = true }
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO +
        kotlinx.coroutines.CoroutineExceptionHandler { _, t -> android.util.Log.w("PiduxRepo", t) })

    private val _sessions = MutableStateFlow<List<Session>>(emptyList())
    val sessions: StateFlow<List<Session>> = _sessions.asStateFlow()

    private val _archived = MutableStateFlow<List<Session>>(emptyList())
    val archivedSessions: StateFlow<List<Session>> = _archived.asStateFlow()

    private val _connected = MutableStateFlow(false)
    val connected: StateFlow<Boolean> = _connected.asStateFlow()

    /** Raw realtime events for the currently open chat screen. */
    val events = MutableSharedFlow<ServerEvent>(extraBufferCapacity = 256, onBufferOverflow = BufferOverflow.DROP_OLDEST)

    /** session id -> last message preview (for notifications and list subtitles). */
    private val _previews = MutableStateFlow<Map<String, String>>(emptyMap())
    val previews: StateFlow<Map<String, String>> = _previews.asStateFlow()

    /** Called by the service to raise completion notifications. */
    var onAgentSettled: ((Session) -> Unit)? = null

    private var ws: WebSocket? = null
    private var okHttp: OkHttpClient? = null
    private var connectJob: kotlinx.coroutines.Job? = null
    private var refreshJob: kotlinx.coroutines.Job? = null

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

    fun configure(baseUrl: String, token: String) {
        api.baseUrl = baseUrl
        api.token = token
    }

    fun start() {
        if (!api.isConfigured) return
        connectJob?.cancel()
        connectJob = scope.launch {
            while (true) {
                connectOnce()
                delay(2000)
            }
        }
        // refresh the session list on a heartbeat — never rely solely on the
        // websocket or the one-shot startup fetch
        refreshJob?.cancel()
        refreshJob = scope.launch {
            while (true) {
                refreshSessions()
                delay(10_000)
            }
        }
    }

    /** Force liveness checks (call on app resume / network change). */
    fun ensureConnected() {
        if (!api.isConfigured) return
        if (!_connected.value) {
            // restart the connect loop outright
            start()
        } else {
            // ping-probe: if the socket is a zombie the failed write triggers
            // onFailure -> the connect loop re-dials
            val w = ws
            if (w != null && !w.send("{\"type\":\"ping_probe\"}")) {
                _connected.value = false
                start()
            } else {
                scope.launch { refreshSessions() }
            }
        }
    }

    fun stop() {
        connectJob?.cancel()
        ws?.cancel()
        ws = null
        _connected.value = false
    }

    private fun connectOnce() {
        val client = OkHttpClient.Builder().pingInterval(10, java.util.concurrent.TimeUnit.SECONDS).build()
        okHttp = client
        val latch = java.util.concurrent.CountDownLatch(1)
        val request = Request.Builder().url(api.wsUrl()).build()
        val opened = java.util.concurrent.atomic.AtomicBoolean(false)
        val handle = client.newWebSocket(request, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                opened.set(true)
                ws = webSocket
                _connected.value = true
                scope.launch { refreshSessions() }
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                val ev = try {
                    json.decodeFromString<ServerEvent>(text)
                } catch (_: Exception) {
                    return
                }
                handle(ev)
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                _connected.value = false
                ws = null
                client.dispatcher.executorService.shutdown()
                latch.countDown()
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                _connected.value = false
                ws = null
                client.dispatcher.executorService.shutdown()
                latch.countDown()
            }
        })
        // watchdog: fail fast on stalled handshakes, and hard-rotate even
        // healthy sockets at 60s — guarantees recovery even if OkHttp never
        // reports the failure (half-open TCP after radio sleep / NAT expiry)
        scope.launch {
            var waited = 0L
            while (!opened.get() && waited < 12_000) { delay(500); waited += 500 }
            if (opened.get()) delay(60_000) // keep a healthy socket at most 60s
            runCatching { handle.cancel() }
            latch.countDown()
        }
        try {
            latch.await()
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
        }
    }

    private fun handle(ev: ServerEvent) {
        // Process synchronously on the websocket thread: preserves event order
        // and guarantees delivery ordering to collectors.
        when (ev.type) {
            "session" -> {
                val s = (ev.data as? JsonObject)?.let { json.decodeFromJsonElement(Session.serializer(), it) }
                if (s != null) upsert(s)
            }
            "status" -> {
                val st = (ev.data as? JsonObject)?.get("status")?.jsonPrimitive?.contentOrNull
                val id = ev.sessionId ?: return
                _sessions.value = _sessions.value.map {
                    if (it.id == id) it.copy(status = st ?: it.status) else it
                }
            }
            "message" -> {
                val id = ev.sessionId ?: return
                val entry = ev.data?.jsonObject
                val role = entry?.get("message")?.jsonObject?.get("role")?.jsonPrimitive?.contentOrNull ?: ""
                val text = extractText(entry)
                if (role == "user" || role == "assistant") {
                    _previews.value = _previews.value + (id to text)
                }
                _sessions.value = _sessions.value.map {
                    if (it.id == id) it.copy(messageCount = it.messageCount + 1) else it
                }
            }
            "agent_settled" -> {
                val id = ev.sessionId ?: return
                val s = _sessions.value.find { it.id == id } ?: return
                _sessions.value = _sessions.value.map {
                    if (it.id == id) it.copy(status = "idle", lastActiveAt = java.time.Instant.now().toString()) else it
                }
                runCatching { onAgentSettled?.invoke(s) }
            }
            else -> Unit
        }
        events.tryEmit(ev)
    }

    fun upsert(s: Session) {
        if (s.archived) {
            _sessions.value = _sessions.value.filterNot { it.id == s.id }
            val list = _archived.value.toMutableList()
            val i = list.indexOfFirst { it.id == s.id }
            if (i >= 0) list[i] = s else list.add(0, s)
            _archived.value = list.sortedByDescending { it.lastActiveAt }
        } else {
            _archived.value = _archived.value.filterNot { it.id == s.id }
            val list = _sessions.value.toMutableList()
            val i = list.indexOfFirst { it.id == s.id }
            if (i >= 0) list[i] = s else list.add(0, s)
            _sessions.value = list.sortedByDescending { it.lastActiveAt }
        }
    }

    suspend fun refreshSessions() {
        try {
            val list = api.sessions()
            _sessions.value = list.filter { !it.archived }.sortedByDescending { it.lastActiveAt }
            try { _archived.value = api.sessionsArchived().sortedByDescending { it.lastActiveAt } } catch (_: Exception) {}
            val known = list.filter { it.messageCount > 0 }.take(12)
            val pv = _previews.value.toMutableMap()
            for (s in known) if (!pv.containsKey(s.id)) {
                try {
                    val msgs = api.messages(s.id, limit = 20)
                    msgs.lastOrNull { it.role == "user" || it.role == "assistant" }?.let { pv[s.id] = it.text }
                } catch (_: Exception) {
                }
            }
            _previews.value = pv
        } catch (_: Exception) {
            _connected.value = false
        }
    }

    private fun extractText(entry: JsonObject?): String {
        val content = entry?.get("message")?.jsonObject?.get("content") ?: return ""
        return try {
            if (content is kotlinx.serialization.json.JsonArray) {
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
