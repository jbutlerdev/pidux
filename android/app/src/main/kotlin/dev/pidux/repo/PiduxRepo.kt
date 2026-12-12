package dev.pidux.repo

import android.content.Context
import androidx.datastore.preferences.core.edit
import dev.pidux.KEY_MDRENDER_CFG
import dev.pidux.KEY_QA_CALL
import dev.pidux.KEY_QA_PROMPT
import dev.pidux.KEY_NOTIF_CFG
import dev.pidux.KEY_PALETTE_CFG
import dev.pidux.KEY_SERVERS
import dev.pidux.KEY_TTS_CFG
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
import kotlinx.coroutines.flow.first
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
    /** Cloudflare Access service token (optional). When the daemon sits behind
     *  Cloudflare Access, these are sent as CF-Access-Client-Id /
     *  CF-Access-Client-Secret headers so Access admits the request without a
     *  browser login. Both must be set to have any effect. */
    val cfClientId: String = "",
    val cfClientSecret: String = "",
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
    cfClientId: String = "",
    cfClientSecret: String = "",
): ServerConfig {
    var id = baseUrl.trim().ifBlank { "server-${System.currentTimeMillis()}" }
    if (existing.any { it.id == id }) id += "#" + System.currentTimeMillis()
    return ServerConfig(id = id, name = name, baseUrl = baseUrl.trim(), token = token.trim(),
        cfClientId = cfClientId.trim(), cfClientSecret = cfClientSecret.trim())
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

    // ── Settings persistence ─────────────────────────────────────────────────
    //
    // TtsConfig/NotifPolicy/ChatPalette/mdRender used to live only in these
    // MutableStateFlows — every app restart silently reset them, which is
    // why 'TTS prefetch doesn't seem to be working': it was off again after
    // each relaunch, along with the URL and token that made it usable at
    // all. attach() hydrates at process start (PiduxApp.onCreate); setters
    // write through to DataStore.

    private var appCtx: android.content.Context? = null

    fun attach(ctx: android.content.Context) {
        val c = ctx.applicationContext
        appCtx = c
        scope.launch {
            val prefs = c.dataStore.data.first()
            prefs[KEY_TTS_CFG]?.let { raw ->
                runCatching { json.decodeFromString(TtsConfig.serializer(), raw) }
                    .getOrNull()?.let { _tts.value = it }
            }
            prefs[KEY_NOTIF_CFG]?.let { raw ->
                runCatching { json.decodeFromString(NotifPolicy.serializer(), raw) }
                    .getOrNull()?.let { _notifPolicy.value = it }
            }
            prefs[KEY_PALETTE_CFG]?.let { raw ->
                runCatching { json.decodeFromString(ChatPalette.serializer(), raw) }
                    .getOrNull()?.let { _chatPalette.value = it }
            }
            prefs[KEY_MDRENDER_CFG]?.let { _mdRender.value = it == "1" }
            prefs[KEY_QA_PROMPT]?.let { qaPrompt = it }
            prefs[KEY_QA_CALL]?.let { qaCall = it }
            // One-time migration from the pre-server-side per-field TTS
            // prefs: carry the device's enable + speed across so the
            // speaker doesn't vanish under existing users.
            if (prefs[KEY_TTS_CFG] == null) {
                val legacy = c.getSharedPreferences("pidux", android.content.Context.MODE_PRIVATE)
                if (legacy.contains("tts_enabled")) {
                    _tts.value = TtsConfig(
                        enabled = legacy.getBoolean("tts_enabled", false),
                        speed = prefs[dev.pidux.KEY_TTS_SPEED] ?: 1f,
                    )
                }
            }
        }
    }

    private fun persist(key: androidx.datastore.preferences.core.Preferences.Key<String>, value: String) {
        val c = appCtx ?: return
        scope.launch { c.dataStore.edit { it[key] = value } }
    }

    // ── Connection diagnostics (tag: pidux.diag) ───────────────────────────────
    //
    // Field diagnosis for the intermittent websocket/REST drops on Android 16+
    // (local-network-permission enforcement, transient default-network switches,
    // radio stalls). Key discriminator: if the socket dies while the network
    // callback below stays silent (default network stays available+validated),
    // connectivity is NOT at fault and per-uid packet drops (firewall /
    // ACCESS_LOCAL_NETWORK enforcement) are the prime suspect.
    private val diagRing = ArrayDeque<String>()
    @Volatile private var lastNetState = ""
    @Volatile private var lastRestErrAt = 0L

    /** One timestamped diagnostics line → logcat (tag pidux.diag) + ring buffer. */
    internal fun mark(msg: String) {
        val line = "et=${android.os.SystemClock.elapsedRealtime()} " +
            "${java.text.SimpleDateFormat("HH:mm:ss", java.util.Locale.US).format(java.util.Date())} $msg"
        synchronized(diagRing) {
            if (diagRing.size >= 500) diagRing.removeFirst()
            diagRing.addLast(line)
        }
        android.util.Log.i("pidux.diag", msg)
    }

    /** Recent diagnostics lines, e.g. for the crash-reporter upload. */
    fun diagDump(): String = synchronized(diagRing) { diagRing.joinToString("\n") }

    internal fun restFail(server: String, err: Throwable, url: String) {
        val now = System.currentTimeMillis()
        if (now - lastRestErrAt < 5_000) return // throttle: refresh runs every 10s
        lastRestErrAt = now
        mark("REST FAIL [$server] ${err::class.simpleName}: ${err.message} url=$url")
    }

    // ── Network watchdog ──────────────────────────────────────────────────────
    //
    // If a drop coincides with `net onLost` / an iface change (wlan0 ↔ tun0),
    // the network layer caused it; if nothing fires, the kernel kept the link
    // up and something per-uid silently discarded our packets.
    @Volatile private var netWatched = false

    fun startNetworkWatch(ctx: android.content.Context) {
        if (netWatched) return
        netWatched = true
        val cm = ctx.getSystemService(android.content.Context.CONNECTIVITY_SERVICE)
            as android.net.ConnectivityManager
        val cb = object : android.net.ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: android.net.Network) {
                mark("net onAvailable network=$network — hard-cycling all sockets")
                // Sockets opened on the previous network handle are zombies: the
                // kernel tears them down silently and OkHttp won't notice until a
                // ping times out. Cut everything and reconnect immediately.
                forceReconnectAll()
            }
            override fun onLost(network: android.net.Network) {
                mark("net onLost network=$network")
            }
            override fun onUnavailable() {
                mark("net onUnavailable")
            }
            override fun onCapabilitiesChanged(
                network: android.net.Network,
                caps: android.net.NetworkCapabilities,
            ) {
                val s = "net caps validated=" +
                    caps.hasCapability(android.net.NetworkCapabilities.NET_CAPABILITY_VALIDATED) +
                    " notVpn=" + caps.hasCapability(android.net.NetworkCapabilities.NET_CAPABILITY_NOT_VPN) +
                    " transport=" + caps.transportInfo?.javaClass?.simpleName +
                    " unmetered=" + caps.hasCapability(android.net.NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
                if (s != lastNetState) {
                    lastNetState = s
                    mark(s)
                }
            }
            override fun onLinkPropertiesChanged(
                network: android.net.Network,
                lp: android.net.LinkProperties,
            ) {
                mark("net links iface=" + lp.interfaceName +
                    " addrs=" + lp.linkAddresses.joinToString(",") { it.address.hostAddress ?: "?" })
            }
        }
        runCatching { cm.registerDefaultNetworkCallback(cb) }
            .onSuccess { mark("net watcher registered (default callback)") }
            .onFailure { mark("net watcher FAILED ${it::class.simpleName}: ${it.message}") }
    }

    private val conns = java.util.concurrent.ConcurrentHashMap<String, ServerConn>()

    /** Cancel every live socket (healthy or not) and make the connect loops retry now. */
    fun forceReconnectAll() {
        conns.values.forEach { it.hardCycle() }
    }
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

    // --- notification policy (phase 1) ------------------------------------
    /** Per-event on/off + coarse urgency (0 silent, 1 normal, 2 urgent); the
     *  service maps urgency to a notification channel so the OS settings
     *  screen remains the fine-grained dial for sound/peeking. */
    @Serializable
    data class NotifPolicy(
        val done: Boolean = true,
        val input: Boolean = true,
        val error: Boolean = true,
        val urgDone: Int = 1,
        val urgInput: Int = 2,
        val urgError: Int = 2,
    )
    private val _notifPolicy = MutableStateFlow(NotifPolicy())
    val notifPolicy: StateFlow<NotifPolicy> = _notifPolicy.asStateFlow()
    fun setNotifPolicy(p: NotifPolicy) {
        _notifPolicy.value = p
        persist(KEY_NOTIF_CFG, json.encodeToString(NotifPolicy.serializer(), p))
    }

    /** Chat palette overrides (Settings → Display options). Hex strings
     *  (#AARRGGBB/#RRGGBB); null = follow the Material theme. */
    @Serializable
    data class ChatPalette(
        val userBubble: String? = null,
        val userLink: String? = null,
        val asstBubble: String? = null,
        val asstLink: String? = null,
        val background: String? = null,
    )
    private val _chatPalette = MutableStateFlow(ChatPalette())
    val chatPalette: StateFlow<ChatPalette> = _chatPalette.asStateFlow()
    fun setChatPalette(p: ChatPalette) {
        _chatPalette.value = p
        persist(KEY_PALETTE_CFG, json.encodeToString(ChatPalette.serializer(), p))
    }

    /** Per-device TTS switches (Settings → Voice). Everything that
     *  describes HOW speech is produced — endpoint URL, upstream token,
     *  voice, rewrite prompt, prefetch policy — moved to the daemon
     *  (internal/tts, GET/PUT /api/tts/config) so phone and tablet share
     *  one voice, one cache and one setup. What stays here is genuinely
     *  per-device: whether THIS device shows the speaker, and whether the
     *  listener wants a personal speed override. */
    @Serializable
    data class TtsConfig(
        val enabled: Boolean = false,
        /** Playback speed override sent with each request; 1f = whatever
         *  the server is configured for (Settings → Voice → Speed). */
        val speed: Float = 1f,
    ) {
        val usable get() = enabled
    }
    private val _tts = MutableStateFlow(TtsConfig())
    val tts: StateFlow<TtsConfig> = _tts.asStateFlow()
    fun setTts(c: TtsConfig) {
        _tts.value = c
        persist(KEY_TTS_CFG, json.encodeToString(TtsConfig.serializer(), c))
    }

    /** Sessions blocked on a ctx.ui dialog (select/confirm/input/editor),
     *  i.e. waiting for someone to answer. */
    private val _needsInput = MutableStateFlow<Set<String>>(emptySet())
    val needsInput: StateFlow<Set<String>> = _needsInput.asStateFlow()

    /** The chat the user is actively looking at; notifications for it are
     *  suppressed (the user is already seeing the screen). */
    @Volatile var openSession: Pair<String, String>? = null
    @Volatile var appResumed: Boolean = true

    var onNeedsInput: ((String) -> Unit)? = null   // sessionId
    var onSessionError: ((String) -> Unit)? = null // sessionId, hosted proc died
    /** sessionId?, message, urgency (0 silent | 1 normal | 2 urgent) */
    var onExtensionNotify: ((String?, String, Int) -> Unit)? = null

    // --- app updates + markdown preference ---
    var updateChannel = "main"
    // Quick access targets (Settings → Quick access): where the lock-screen /
    // launcher-shortcut / Assistant buttons land. Format in PiduxApp keys.
    var qaPrompt = "recent"
    var qaCall = "auto"
    /** Daemon self-update channel ("releases" | "main"), per-server would be
     *  nicer but every lab server follows the same policy in practice. */
    var daemonChannel = "releases"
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

    fun setMdDefault(on: Boolean) {
        _mdRender.value = on
        persist(KEY_MDRENDER_CFG, if (on) "1" else "0")
    }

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
                existing.config != cfg -> {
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

    /**
     * Refresh every upstream's session list. Runs on the repo's own scope, NOT
     * the caller's: UI call sites invoke this from LaunchedEffect, and letting
     * composition cancellation reach the in-flight OkHttp calls made
     * refreshSessions() mark the connection dead and tear down perfectly
     * healthy websockets whenever the user navigated screens.
     */
    fun refreshAll() { conns.values.forEach { c -> scope.launch { runCatching { c.refreshSessions() } } } }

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

        val api = PiduxApi(config.baseUrl, config.token, config.cfClientId, config.cfClientSecret)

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
            // Idempotent: the connect loop self-retries every 2s, so re-"start"ing
            // (service onStartCommand, ensureConnected, UI resume) must NOT cancel
            // the running loop — that was tearing down live websockets.
            if (connectJob?.isActive == true) return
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

        /** Drop the socket even if it looks healthy and retry immediately. */
        fun hardCycle() {
            runCatching { ws?.cancel() }
            start()  // idempotent; restarts the loop if it died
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
            val w = ws
            if (connected.value && w != null) {
                if (!w.send("{\"type\":\"ping_probe\"}")) {
                    mark("[${config.shortName}] ensureConnected: ping_probe send FAILED → cycling socket")
                    connected.value = false
                    w.cancel()  // fires onFailure → latch releases → connect loop retries
                    start()     // idempotent; ensures the loop is alive
                } else {
                    scope.launch { refreshSessions() }
                }
            } else {
                mark("[${config.shortName}] ensureConnected: not connected → ensure loops running")
                start()
            }
        }

        private fun connectOnce(myGen: Int) {
            val client = OkHttpClient.Builder()
                .protocols(listOf(okhttp3.Protocol.HTTP_1_1))  // see PiduxApi: avoid nginx h2 reload resets
                .pingInterval(10, java.util.concurrent.TimeUnit.SECONDS).build()
            val latch = java.util.concurrent.CountDownLatch(1)
            val request = api.withAccess(Request.Builder().url(api.wsUrl())).build()
            val opened = java.util.concurrent.atomic.AtomicBoolean(false)
            val msgCount = java.util.concurrent.atomic.AtomicLong()
            var openedAt = 0L
            mark("[${config.shortName}] ws connecting ${api.baseUrl}")
            val handle = client.newWebSocket(request, object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: Response) {
                    if (myGen != generation) { webSocket.cancel(); return }
                    opened.set(true)
                    openedAt = android.os.SystemClock.elapsedRealtime()
                    ws = webSocket
                    connected.value = true
                    mark("[${config.shortName}] ws OPEN http=${response.code}")
                    PiduxRepo.rebuild()
                    scope.launch { refreshSessions() }
                }

                override fun onMessage(webSocket: WebSocket, text: String) {
                    val n = msgCount.incrementAndGet()
                    if (n % 100 == 0L) mark("[${config.shortName}] ws alive, $n msgs")
                    val ev = try {
                        json.decodeFromString<ServerEvent>(text)
                    } catch (e: Exception) {
                        if (n <= 3) mark("[${config.shortName}] ws msg parse error ${e::class.simpleName}: ${e.message} head=${text.take(80)}")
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
                    mark("[${config.shortName}] ws FAILURE ${t::class.simpleName}: ${t.message} " +
                        "http=${response?.code} msgs=${msgCount.get()} " +
                        "up=${if (openedAt > 0) "${android.os.SystemClock.elapsedRealtime() - openedAt}ms" else "never-opened"} — " +
                        "if no 'net' line fired at this time, suspect per-uid packet drop")
                    latch.countDown()
                }

                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    connected.value = false
                    ws = null
                    client.dispatcher.executorService.shutdown()
                    PiduxRepo.rebuild()
                    mark("[${config.shortName}] ws CLOSED code=$code reason='$reason' msgs=${msgCount.get()}")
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
                    mark("[${config.shortName}] ws HANDSHAKE STALLED >12s (TCP/WS never opened) — " +
                        "classic symptom of per-uid network block, not server down")
                    runCatching { handle.cancel() }
                    latch.countDown()
                } else {
                    delay(30 * 60_000)
                    if (myGen == generation) {
                        mark("[${config.shortName}] ws 30-min last-resort rotation")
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
                    when (st) {
                        "exited" -> {
                            _needsInput.value = _needsInput.value - id
                            runCatching { onSessionError?.invoke(id) }
                        }
                        // answering a dialog unblocks the agent: any real
                        // progress means nobody is waiting on input anymore
                        "idle", "running" -> _needsInput.value = _needsInput.value - id
                    }
                }
                "session_ui" -> {
                    val id = ev.sessionId
                    val o = ev.data?.jsonObject ?: return
                    when (o["method"]?.jsonPrimitive?.contentOrNull) {
                        "select", "confirm", "input", "editor" -> {
                            if (id != null) {
                                _needsInput.value = _needsInput.value + id
                                runCatching { onNeedsInput?.invoke(id) }
                            }
                        }
                        "ui_resolved" ->
                            if (id != null) _needsInput.value = _needsInput.value - id
                        "notify" -> {
                            val msg = o["message"]?.jsonPrimitive?.contentOrNull ?: return
                            val urg = when (o["urgency"]?.jsonPrimitive?.contentOrNull) {
                                "silent" -> 0
                                "urgent" -> 2
                                else -> 1
                            }
                            runCatching { onExtensionNotify?.invoke(id, msg, urg) }
                        }
                        else -> Unit // setStatus/setWidget/setTitle: no surface yet
                    }
                }
                "message" -> {
                    val id = ev.sessionId ?: return
                    val entry = ev.data?.jsonObject
                    val role = entry?.get("message")?.jsonObject?.get("role")?.jsonPrimitive?.contentOrNull ?: ""
                    val plain = plainText(entry)
                    // Only ever preview *readable* text: a tool-call-only
                    // assistant turn must not clobber the last real message
                    // (that's what completion notifications show).
                    if ((role == "user" || role == "assistant") && plain.isNotBlank()) {
                        previews.value = previews.value + (id to plain)
                    }
                    sessions.value = sessions.value.map {
                        if (it.id == id) it.copy(messageCount = it.messageCount + 1) else it
                    }
                }
                "agent_settled" -> {
                    val id = ev.sessionId ?: return
                    _needsInput.value = _needsInput.value - id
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
                        msgs.lastOrNull {
                            (it.role == "user" || it.role == "assistant") && it.text.isNotBlank()
                        }?.let { pv[s.id] = it.text }
                    } catch (_: Exception) {
                    }
                }
                previews.value = pv
            } catch (e: Exception) {
                // NEVER flip `connected` here: REST liveness is not websocket
                // liveness. Composition cancellations and transient REST errors
                // used to mark healthy WS connections dead, and the following
                // ensureConnected() then recreated both live sockets — the
                // websocket flap. `connected` is owned solely by WS callbacks
                // (and the ping_probe send probe in ensureConnected).
                val cancelled = e is kotlinx.coroutines.CancellationException ||
                    e::class.simpleName?.contains("Cancellation") == true
                if (!cancelled) restFail(config.shortName, e, api.baseUrl + "/api/v1/sessions")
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

        /** Text blocks only, no tool/image placeholders — used for previews
         *  so a tool-call-only turn reads as "no new text" rather than
         *  replacing the preview with ⟨tool:bash⟩. */
        private fun plainText(entry: JsonObject?): String {
            val content = entry?.get("message")?.jsonObject?.get("content") ?: return ""
            return try {
                if (content is JsonArray) {
                    content.mapNotNull {
                        it.jsonObject["text"]?.jsonPrimitive?.contentOrNull
                    }.joinToString("\n")
                        // attachment marker is chrome, not content — the
                        // preview (and pings) should not carry it
                        .lines().filterNot { it.trim().startsWith("[pidux attachments]:") }
                        .joinToString("\n").trim()
                } else content.jsonPrimitive.contentOrNull?.trim() ?: ""
            } catch (_: Exception) {
                ""
            }
        }
    }
}
