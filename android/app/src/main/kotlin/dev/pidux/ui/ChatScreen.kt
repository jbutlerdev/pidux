@file:OptIn(androidx.compose.foundation.ExperimentalFoundationApi::class)

package dev.pidux.ui

import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.PickVisualMediaRequest
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.Image
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.input.key.Key
import androidx.compose.ui.input.key.KeyEventType
import androidx.compose.ui.input.key.key
import androidx.compose.ui.input.key.type
import androidx.compose.ui.input.key.isCtrlPressed
import androidx.compose.ui.input.key.onPreviewKeyEvent
import androidx.compose.ui.layout.ContentScale
import android.content.Intent
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Mic
import androidx.compose.material.icons.filled.Phone
import androidx.compose.material.icons.filled.Image
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.AutoAwesome
import androidx.compose.material.icons.filled.Bolt
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Build
import androidx.compose.material.icons.filled.Description
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material.icons.filled.VisibilityOff
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.Stop
import androidx.compose.material.icons.filled.VolumeUp
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.scale
import androidx.compose.ui.focus.onFocusEvent
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalLifecycleOwner
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextDecoration
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import dev.pidux.api.AiModel
import dev.pidux.api.ChatMessage
import dev.pidux.api.ContextUsage
import dev.pidux.api.Session
import dev.pidux.api.SessionStats
import dev.pidux.api.SlashCommand
import dev.pidux.api.UIComponent
import dev.pidux.repo.PiduxRepo
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.datastore.preferences.core.edit
import dev.pidux.dataStore
import kotlinx.coroutines.delay
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.coroutines.launch
import dev.pidux.api.PiduxApi
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.doubleOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.JsonElement
import kotlin.math.roundToInt

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ChatScreen(serverId: String, sessionId: String, onBack: () -> Unit,
               onOpenFile: (String) -> Unit = {},
               onCall: (() -> Unit)? = null) {
    val api = PiduxRepo.apiFor(serverId)
    val scope = rememberCoroutineScope()

    var session by remember { mutableStateOf<Session?>(null) }
    val messages = remember { mutableStateListOf<ChatMessage>() }
    // Persistent command feedback (extension notify, built-in command
    // results) as transcript bubbles. A bare root command like "/cron"
    // is the user asking "what can I do?" — the answer must stay on
    // screen, not flash by as a 5s toast.
    val hints = remember(sessionId) { mutableStateListOf<String>() }
    // Settings → Display options overrides (null = theme default)
    val pal by PiduxRepo.chatPalette.collectAsState()
    // tablet / large screens: center the chat in a readable content column
    // and let bubbles use the room instead of a phone-sized sliver
    val screenW = LocalConfiguration.current.screenWidthDp
    val wide = screenW >= 600
    val colWidth = if (wide) 760.dp else 10000.dp
    val bubbleMax = if (wide) (screenW * 0.62f).dp.coerceAtMost(560.dp) else 340.dp
    fun addHint(m: String) {
        if (m.isBlank() || hints.lastOrNull() == m) return
        hints.add(m)
        while (hints.size > 6) hints.removeAt(0)
    }
    val seen = remember { mutableSetOf<String>() }
    var streaming by remember { mutableStateOf<String?>(null) }
    // what the agent is doing while status==running, from the daemon's
    // "activity" events: "Thinking…" vs "Running bash · ls -la…" (null
    // falls back to the generic "working…")
    var activityLabel by remember(sessionId) { mutableStateOf<String?>(null) }
    var input by remember { mutableStateOf("") }
    var sending by remember { mutableStateOf(false) }
    var loadingOlder by remember { mutableStateOf(false) }
    var oldestRowid by remember { mutableStateOf(0L) }
    var lastRowid by remember { mutableStateOf(0L) }
    var noMoreOlder by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }
    var menuOpen by remember { mutableStateOf(false) }
    var renameOpen by remember { mutableStateOf(false) }
    var convertConfirm by remember { mutableStateOf(false) }
    var renameText by remember { mutableStateOf("") }
    var generating by remember { mutableStateOf(false) }
    var renderMd by remember(sessionId) { mutableStateOf(PiduxRepo.mdRender.value) }
    val context = androidx.compose.ui.platform.LocalContext.current

    // ── slash commands (extensions, prompt templates, skills, built-ins) ──
    var commands by remember { mutableStateOf<List<SlashCommand>>(emptyList()) }
    /** blocked ctx.ui dialog from the hosted session (extension_ui_request) */
    var uiReq by remember { mutableStateOf<JsonObject?>(null) }
    var uiText by remember { mutableStateOf("") }
    var snackbar by remember { mutableStateOf<String?>(null) }

    // Native speech-to-text via the system SpeechRecognizer (Google engine),
    // driving the callbacks directly instead of the result-passing sheet:
    // partials stream into the field's placeholder while speaking, the final
    // transcript appends to the draft. Tap again to stop early. Needs
    // RECORD_AUDIO (runtime prompt, once).
    var listening by remember { mutableStateOf(false) }
    var heard by remember { mutableStateOf<String?>(null) }
    var pendingSpeak by remember { mutableStateOf(false) }
    // user intent while the mic button is "held" — the free-form service
    // caps each recognition session, so we keep restarting it until the
    // user taps to stop (this is what Gboard does behind its long-form
    // stream; our restart loop dodges the cutoff the user hit twice).
    var dictating by remember { mutableStateOf(false) }
    var emptyStreak by remember { mutableStateOf(0) }
    val mainHandler = remember { android.os.Handler(android.os.Looper.getMainLooper()) }
    val recognizer = remember { mutableStateOf<android.speech.SpeechRecognizer?>(null) }
    val dictationIntent: () -> Intent = {
        Intent(android.speech.RecognizerIntent.ACTION_RECOGNIZE_SPEECH).apply {
            putExtra(android.speech.RecognizerIntent.EXTRA_LANGUAGE_MODEL,
                android.speech.RecognizerIntent.LANGUAGE_MODEL_FREE_FORM)
            // Samsung's recognizer silently returns an EMPTY result array
            // unless EXTRA_LANGUAGE is set (Google ignores it).
            putExtra(android.speech.RecognizerIntent.EXTRA_LANGUAGE,
                java.util.Locale.getDefault().toLanguageTag())
            putExtra(android.speech.RecognizerIntent.EXTRA_PARTIAL_RESULTS, true)
            putExtra(android.speech.RecognizerIntent.EXTRA_MAX_RESULTS, 1)
            if (android.os.Build.VERSION.SDK_INT >= 23)
                putExtra("android.speech.extra.PREFER_OFFLINE", true)
        }
    }
    fun resumeDictation() {
        mainHandler.postDelayed(
            { if (dictating) recognizer.value?.startListening(dictationIntent()) }, 250)
    }
    val micPermLauncher = rememberLauncherForActivityResult(
        ActivityResultContracts.RequestPermission()
    ) { granted ->
        if (granted) pendingSpeak = true
        else snackbar = "Microphone permission is needed to dictate"
    }
    val startDictation: () -> Unit = {
        if (!android.speech.SpeechRecognizer.isRecognitionAvailable(context)) {
            snackbar = "No speech recognizer on this device"
        } else if (context.checkSelfPermission(android.Manifest.permission.RECORD_AUDIO)
            != android.content.pm.PackageManager.PERMISSION_GRANTED
        ) {
            micPermLauncher.launch(android.Manifest.permission.RECORD_AUDIO)
        } else if (!listening) {
            val rec = recognizer.value
                ?: android.speech.SpeechRecognizer.createSpeechRecognizer(context).also { r ->
                    r.setRecognitionListener(object : android.speech.RecognitionListener {
                        override fun onReadyForSpeech(b: android.os.Bundle?) { listening = true }
                        override fun onBeginningOfSpeech() {}
                        override fun onRmsChanged(v: Float) {}
                        override fun onBufferReceived(b: ByteArray?) {}
                        override fun onEndOfSpeech() {}
                        override fun onEvent(e: Int, b: android.os.Bundle?) {}
                        override fun onError(e: Int) {
                            android.util.Log.d("pidux-mic", "error $e")
                            val transient = e == android.speech.SpeechRecognizer.ERROR_NO_MATCH ||
                                e == android.speech.SpeechRecognizer.ERROR_SPEECH_TIMEOUT ||
                                e == android.speech.SpeechRecognizer.ERROR_CLIENT ||
                                e == android.speech.SpeechRecognizer.ERROR_SERVER ||
                                e == android.speech.SpeechRecognizer.ERROR_NETWORK ||
                                e == android.speech.SpeechRecognizer.ERROR_RECOGNIZER_BUSY
                            if (transient) {
                                // Gboard-style continuation: the free-form
                                // service caps sessions and throws transient
                                // errors; keep restarting while the user
                                // still intends to dictate.
                                if (dictating && ++emptyStreak < 20) resumeDictation()
                                else {
                                    dictating = false; listening = false; heard = null
                                    snackbar = "Didn't catch that"
                                }
                            } else {
                                dictating = false; listening = false; heard = null
                            }
                        }
                        override fun onPartialResults(b: android.os.Bundle?) {
                            heard = b?.getStringArrayList(android.speech.RecognizerIntent.EXTRA_RESULTS)
                                ?.firstOrNull()
                            if (!heard.isNullOrBlank()) emptyStreak = 0
                        }
                        override fun onResults(b: android.os.Bundle?) {
                            var t = b?.getStringArrayList(android.speech.RecognizerIntent.EXTRA_RESULTS)
                                ?.firstOrNull()?.trim().orEmpty()
                            if (t.isEmpty()) {
                                // Samsung's recognizer has been seen to park
                                // results under oddly-cased keys (EXTRA_results…).
                                t = b?.keySet()?.firstOrNull { it.contains("result", true) }
                                    ?.let { b.getStringArrayList(it)?.firstOrNull()?.trim().orEmpty() }
                                    .orEmpty()
                            }
                            android.util.Log.d("pidux-mic",
                                "final len=${t.length} keys=${b?.keySet()?.joinToString()}")
                            if (t.isNotEmpty()) {
                                input = if (input.isBlank()) t else "${input.trimEnd()} $t"
                                emptyStreak = 0
                            }
                            if (dictating) resumeDictation()
                            else { listening = false; heard = null }
                        }
                    })
                    recognizer.value = r
                }
            heard = null
            dictating = true
            emptyStreak = 0
            rec.startListening(dictationIntent())
        }
    }
    // permission dialog accepted → begin dictation immediately
    LaunchedEffect(pendingSpeak) {
        if (pendingSpeak) { pendingSpeak = false; startDictation() }
    }
    androidx.compose.runtime.DisposableEffect(Unit) {
        onDispose { recognizer.value?.destroy(); recognizer.value = null }
    }

    // TTS pre-warm used to live here; it now runs in the daemon (it
    // synthesises on agent_settled for every session, warm or not), so
    // every device hears instant audio without any client loop.

    var runningCommand by remember { mutableStateOf<String?>(null) }
    // Images picked in the composer, waiting to ride along with the next
    // prompt (vision attachments). Downscaled + re-encoded on pick.
    var pendingImages by remember { mutableStateOf<List<DraftImage>>(emptyList()) }
    val appContext = context
    val imagePicker = rememberLauncherForActivityResult(
        ActivityResultContracts.PickMultipleVisualMedia(4),
    ) { uris ->
        if (uris.isEmpty()) return@rememberLauncherForActivityResult
        scope.launch {
            val added = withContext(Dispatchers.IO) {
                uris.mapNotNull { uri ->
                    runCatching {
                        val raw = appContext.contentResolver.openInputStream(uri)?.use { ins ->
                            android.graphics.BitmapFactory.decodeStream(ins)
                        } ?: return@runCatching null
                        // models downscale anyway; keep uploads small
                        val maxEdge = maxOf(raw.width, raw.height)
                        val scaled = if (maxEdge > 1568) {
                            val s = 1568f / maxEdge
                            android.graphics.Bitmap.createScaledBitmap(
                                raw,
                                (raw.width * s).toInt().coerceAtLeast(1),
                                (raw.height * s).toInt().coerceAtLeast(1), true)
                        } else raw
                        val out = java.io.ByteArrayOutputStream()
                        scaled.compress(android.graphics.Bitmap.CompressFormat.JPEG, 82, out)
                        val bytes = out.toByteArray()
                        if (bytes.size > 8 * 1024 * 1024) return@runCatching null
                        val preview = android.graphics.BitmapFactory.decodeByteArray(bytes, 0, bytes.size)
                            ?: return@runCatching null
                        DraftImage(
                            "image/jpeg",
                            android.util.Base64.encodeToString(bytes, android.util.Base64.NO_WRAP),
                            preview.asImageBitmap(),
                        )
                    }.getOrNull()
                }
            }
            if (added.isNotEmpty()) pendingImages = (pendingImages + added).take(8)
        }
    }
    // Arbitrary files waiting to ride with the next prompt; the daemon
    // writes them into the session cwd and the agent reads them itself.
    var pendingFiles by remember { mutableStateOf<List<DraftFile>>(emptyList()) }
    val documentPicker = rememberLauncherForActivityResult(
        ActivityResultContracts.OpenMultipleDocuments(),
    ) { uris ->
        if (uris.isEmpty()) return@rememberLauncherForActivityResult
        scope.launch {
            val added = withContext(Dispatchers.IO) {
                uris.mapNotNull { uri ->
                    runCatching {
                        val name = appContext.contentResolver.query(uri, null, null, null, null)
                            ?.use { c ->
                                val i = c.getColumnIndex(android.provider.OpenableColumns.DISPLAY_NAME)
                                if (i >= 0 && c.moveToFirst()) c.getString(i) else null
                            } ?: uri.lastPathSegment ?: "attachment.bin"
                        // mirror the daemon's safe filename alphabet
                        val safe = name.map {
                            if (it.isLetterOrDigit() || it == '.' || it == '-' || it == '_' || it == ' ') it else '_'
                        }.joinToString("").trim().take(128)
                        if (safe.isBlank() || safe.startsWith(".")) return@runCatching null
                        val bytes = appContext.contentResolver.openInputStream(uri)?.use { it.readBytes() }
                            ?: return@runCatching null
                        if (bytes.isEmpty() || bytes.size > 20 * 1024 * 1024) return@runCatching null
                        DraftFile(safe, android.util.Base64.encodeToString(bytes, android.util.Base64.NO_WRAP), bytes.size)
                    }.getOrNull()
                }
            }
            if (added.isNotEmpty()) pendingFiles = (pendingFiles + added).take(8)
        }
    }
    // context-window gauge (pi's own estimate): pie in the top bar
    var ctxUsage by remember { mutableStateOf<ContextUsage?>(null) }
    var ctxStats by remember { mutableStateOf<SessionStats?>(null) }
    var ctxMenu by remember { mutableStateOf(false) }
    var modelsOpen by remember { mutableStateOf(false) }
    var lastStatus by remember { mutableStateOf("") }

    suspend fun refreshCommands(force: Boolean = false) {
        try { commands = api.commands(sessionId, refresh = force) } catch (_: Exception) {}
    }
    LaunchedEffect(sessionId) { refreshCommands() }

    suspend fun refreshStats() {
        try {
            val st = api.sessionStats(sessionId)
            ctxStats = st
            ctxUsage = st.contextUsage
        } catch (_: Exception) {}
    }
    LaunchedEffect(sessionId) { refreshStats() }
    LaunchedEffect(snackbar) {
        if (snackbar != null) { delay(5000); snackbar = null }
    }

    val listState = rememberLazyListState()
    // reverseLayout: index 0 is the bottom of the chat
    val nearBottom by remember {
        derivedStateOf {
            listState.firstVisibleItemIndex <= 1 &&
                (listState.layoutInfo.visibleItemsInfo.firstOrNull()?.offset ?: 0) >= -200
        }
    }
    var pendingWhileScrolled by remember { mutableStateOf(0) }
    var lastCount by remember { mutableStateOf(0) }

    suspend fun loadInitial() {
        try {
            session = api.session(sessionId)
            val page = api.messages(sessionId, limit = 100)
            messages.clear(); seen.clear()
            for (m in page) if (seen.add(m.entryId)) messages.add(m)
            oldestRowid = page.firstOrNull()?.rowid ?: 0
            lastRowid = page.maxOfOrNull { it.rowid } ?: 0
            noMoreOlder = page.size < 100
            listState.scrollToItem(0)
            error = null // a successful load retires any stale transient failure
        } catch (e: Exception) {
            error = e.message
        }
    }

    LaunchedEffect(sessionId) { loadInitial() }

    // Tell the notification layer which chat is on screen (it skips events
    // for the session the user is already looking at).
    LaunchedEffect(sessionId) {
        PiduxRepo.openSession = serverId to sessionId
        try { kotlinx.coroutines.awaitCancellation() }
        finally { if (PiduxRepo.openSession?.second == sessionId) PiduxRepo.openSession = null }
    }

    // periodic resync: guarantees convergence even if a websocket event is lost
    LaunchedEffect(sessionId) {
        while (true) {
            delay(3500)
            try {
                val s = api.session(sessionId)
                session = s
                if (s.status != "running" && streaming != null) streaming = null
                // the pie should track reality: re-read usage once the agent settles
                if (s.status == "idle" && lastStatus == "running") refreshStats()
                lastStatus = s.status
                val page = api.messages(sessionId, limit = 50, after = lastRowid)
                for (m in page) if (seen.add(m.entryId)) messages.add(m)
                if (page.isNotEmpty()) lastRowid = maxOf(lastRowid, page.maxOf { it.rowid })
                // recovery from a transient failure (e.g. HTTP/2 stream reset that
                // OkHttp retried) must retire the error banner — it was sticking
                // on screen long after the conversation had loaded fine
                if (error != null) error = null
            } catch (_: Exception) {
            }
        }
    }

    // follow the conversation tail as content arrives; count new items while
    // the user is scrolled up so the scroll-to-bottom button can badge them
    LaunchedEffect(messages.size, streaming) {
        if (nearBottom) {
            if (messages.size != lastCount) listState.animateScrollToItem(0)
            pendingWhileScrolled = 0
        } else if (messages.size > lastCount) {
            pendingWhileScrolled += messages.size - lastCount
        }
        lastCount = messages.size
    }
    LaunchedEffect(nearBottom) { if (nearBottom) pendingWhileScrolled = 0 }

    // Declarative UI published for this session: extensions via
    // setComponent, plus daemon-rendered ones (the cron list). Hydrated on
    // open, kept live by component/component_remove hub events.
    var components by remember(sessionId) { mutableStateOf<List<UIComponent>>(emptyList()) }
    LaunchedEffect(sessionId) {
        components = runCatching { api.components(sessionId) }.getOrDefault(emptyList())
    }

    // realtime events for this session
    LaunchedEffect(sessionId) {
        PiduxRepo.events.collect { ev ->
            if (ev.serverId != serverId || ev.sessionId != sessionId) return@collect
            // A malformed/unexpected event payload must never kill the screen/app.
            try { when (ev.type) {
                "component" -> {
                    // extension- or daemon-published UI tree (docs/COMPONENTS.md)
                    val o = ev.data ?: return@collect
                    val c = runCatching {
                        api.json.decodeFromJsonElement(UIComponent.serializer(), o)
                    }.getOrNull() ?: return@collect
                    components = components.filterNot { it.id == c.id } + c
                }
                "component_remove" -> {
                    val cid = (ev.data as? JsonObject)?.get("id")?.jsonPrimitive?.contentOrNull
                        ?: return@collect
                    components = components.filterNot { it.id == cid }
                }
                "message" -> {
                    val entry = ev.data ?: return@collect
                    val entryId = entry.obj()?.get("id")?.jsonPrimitive?.contentOrNull
                        ?: entry.toString().hashCode().toString()
                    val role = roleOf(entry)
                    if (role == "system") return@collect
                    if (seen.add(entryId)) {
                        messages.add(
                            ChatMessage(
                                entryId = entryId,
                                role = role,
                                text = textOf(entry),
                                entry = entry,
                                ts = tsOf(entry) ?: java.time.Instant.now().toString(),
                                rowid = System.currentTimeMillis(),
                            )
                        )
                        if (role == "assistant") streaming = null
                    }
                }
                "delta" -> {
                    val t = (ev.data as? JsonObject)?.get("text")?.jsonPrimitive?.contentOrNull ?: ""
                    streaming = ((streaming ?: "") + t)
                }
                "status" -> {
                    val st = (ev.data as? JsonObject)?.get("status")?.jsonPrimitive?.contentOrNull ?: return@collect
                    session = session?.copy(status = st)
                    activityLabel = if (st == "running") "Thinking…" else null
                }
                "activity" -> {
                    val o = ev.data as? JsonObject ?: return@collect
                    fun field(k: String) = o[k]?.jsonPrimitive?.contentOrNull
                    activityLabel = when (field("kind")) {
                        "tool" -> (listOfNotNull(field("name") ?: "tool", field("detail")?.takeIf { it.isNotBlank() })
                            .joinToString(" · ")) + "…"
                        "thinking" -> "Thinking…"
                        else -> null
                    }
                }
                "agent_settled" -> { streaming = null; activityLabel = null }
                "session_ui" -> {
                    // extension ctx.ui interactions relayed by the daemon:
                    // dialogs block the pi child until answered via /ui,
                    // notify/setStatus are fire-and-forget.
                    val o = ev.data as? JsonObject ?: return@collect
                    when (o["method"]?.jsonPrimitive?.contentOrNull) {
                        "notify" -> addHint(o["message"]?.jsonPrimitive?.contentOrNull ?: "pidux")
                        "select", "confirm", "input", "editor" -> {
                            uiText = o["prefill"]?.jsonPrimitive?.contentOrNull ?: ""
                            uiReq = o
                        }
                        else -> Unit // setStatus/setWidget/setTitle: no surface yet
                    }
                }
                "session" -> {
                    (ev.data as? JsonObject)?.let {
                        session = api.json.decodeFromJsonElement(Session.serializer(), it)
                    }
                }
            } } catch (e: Exception) {
                android.util.Log.w("pidux-chat", "ws event dropped: ${ev.type}", e)
            }
        }
    }

    // load older messages when scrolled to the end (reverseLayout: end = oldest)
    LaunchedEffect(listState) {
        snapshotFlow {
            val info = listState.layoutInfo
            info.totalItemsCount > 0 && info.visibleItemsInfo.lastOrNull()?.index
                ?.let { it >= info.totalItemsCount - 8 } == true
        }.collect { atEnd ->
            if (atEnd && !loadingOlder && !noMoreOlder && oldestRowid > 0) {
                loadingOlder = true
                try {
                    val page = api.messages(sessionId, limit = 100, before = oldestRowid)
                    for (m in page) if (seen.add(m.entryId)) messages.add(m)
                    oldestRowid = page.firstOrNull()?.rowid ?: oldestRowid
                    if (page.size < 100) noMoreOlder = true
                } catch (_: Exception) {
                    noMoreOlder = true
                }
                loadingOlder = false
            }
        }
    }

    val live = session?.live == true

    // Submit a prompt or slash command. Shared by the composer send button
    // and inline actions (e.g. the context pie's "Compact now"), so both
    // get identical slash handling: the working bubble, the built-in result
    // snackbar, and the post-command command-catalogue refresh.
    fun submit(
        text: String,
        fromComposer: Boolean = false,
        images: List<PiduxApi.PromptImage> = emptyList(),
        files: List<PiduxApi.PromptFile> = emptyList(),
        restoreDraft: List<DraftImage> = emptyList(),
        restoreFiles: List<DraftFile> = emptyList(),
    ) {
        val t = text.trim()
        if ((t.isEmpty() && images.isEmpty() && files.isEmpty()) || sending) return
        sending = true
        // Sending ends the dictation session: a hot recognizer would keep
        // transcribing the room straight into the freshly-cleared composer.
        if (dictating || listening) {
            dictating = false
            recognizer.value?.cancel()
            listening = false; heard = null
        }
        pendingWhileScrolled = 0
        scope.launch { listState.animateScrollToItem(0) }
        scope.launch {
            if (t.startsWith("/")) runningCommand = t.substringBefore(' ')
            try {
                val resp = api.sendPrompt(sessionId, t, if (live) "steer" else null, images, files)
                error = null // sent — any earlier transient error is stale
                // A fresh command supersedes whatever help is on screen.
                if (t.startsWith("/")) hints.clear()
                // Surface what the daemon did with the message / slash
                // command: built-in results (compaction numbers, model
                // switch, stats), extension commands that consumed the
                // prompt, and messages parked behind a compaction.
                runCatching {
                    val o = api.json.parseToJsonElement(resp).jsonObject
                    when {
                        o["command"]?.jsonPrimitive?.contentOrNull == "builtin" ->
                            addHint(builtinFeedback(t, o["data"] as? JsonObject))
                        o["disposition"]?.jsonPrimitive?.contentOrNull == "handled" ->
                            snackbar = "Ran " + t.substringBefore(' ')
                        o["disposition"]?.jsonPrimitive?.contentOrNull == "queued" ->
                            snackbar = "Queued — sends when the agent is ready"
                    }
                }
                // slash commands can change the command
                // catalogue itself (/reload re-discovers
                // skills) — bypass the daemon's 20s cache
                if (t.startsWith("/")) { refreshCommands(force = true); refreshStats() }
            } catch (e: Exception) {
                error = e.message
                // A failed send must not swallow the draft (transient 504s,
                // busy rejections): put the text and picked images back —
                // unless a fresh draft started while the request was in flight.
                if (fromComposer) {
                    if (input.isBlank()) input = t
                    if (restoreDraft.isNotEmpty() && pendingImages.isEmpty()) {
                        pendingImages = restoreDraft
                    }
                    if (restoreFiles.isNotEmpty() && pendingFiles.isEmpty()) {
                        pendingFiles = restoreFiles
                    }
                }
            }
            runningCommand = null
            sending = false
        }
    }

    // immediate full resync when the app wakes from sleep; also probes the WS
    val lifecycleOwner = LocalLifecycleOwner.current
    var resumeTick by remember { mutableStateOf(0) }
    DisposableEffect(lifecycleOwner) {
        val obs = LifecycleEventObserver { _, event ->
            if (event == Lifecycle.Event.ON_RESUME) resumeTick++
        }
        lifecycleOwner.lifecycle.addObserver(obs)
        onDispose { lifecycleOwner.lifecycle.removeObserver(obs) }
    }
    LaunchedEffect(resumeTick) {
        if (resumeTick == 0) return@LaunchedEffect
        PiduxRepo.ensureConnected()
        try {
            val s = api.session(sessionId)
            session = s
            if (s.status != "running") streaming = null
            val page = api.messages(sessionId, limit = 100, after = lastRowid)
            for (m in page) if (seen.add(m.entryId)) messages.add(m)
            if (page.isNotEmpty()) lastRowid = maxOf(lastRowid, page.maxOf { it.rowid })
            if (nearBottom) listState.animateScrollToItem(0)
        } catch (_: Exception) {
        }
    }

    Scaffold(
        topBar = {
            TopAppBar(
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back")
                    }
                },
                title = {
                    Column {
                        Text(
                            session?.title ?: "…",
                            style = MaterialTheme.typography.titleMedium,
                            maxLines = 1, overflow = TextOverflow.Ellipsis
                        )
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            // multi-server clarity: which box is this chat on?
                            val cfgs by PiduxRepo.serverConfigs.collectAsState()
                            val cfg = cfgs.firstOrNull { it.id == serverId }
                            if (cfgs.count { it.usable } > 1 && cfg != null) {
                                ServerPill(cfg.shortName, serverColor(cfg.id))
                                Spacer(Modifier.width(6.dp))
                            }
                            if (live) WorkingDots(color = MaterialTheme.colorScheme.primary)
                            Text(
                                listOfNotNull(
                                    if (live) activityLabel ?: "working…" else session?.status,
                                    session?.model,
                                    session?.cwd?.substringAfterLast('/')?.ifBlank { session!!.cwd }
                                ).joinToString(" · "),
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                maxLines = 1, overflow = TextOverflow.Ellipsis
                            )
                        }
                    }
                },
                actions = {
                    if (onCall != null) {
                        // phone-call this conversation: same session, so the
                        // agent keeps every bit of context behind the thread
                        IconButton(onClick = onCall) {
                            Icon(Icons.Filled.Phone, "Voice call",
                                tint = MaterialTheme.colorScheme.primary)
                        }
                    }
                    if (live) {
                        IconButton(onClick = { scope.launch { runCatching { api.abort(sessionId) } } }) {
                            Icon(Icons.Filled.Stop, "Abort", tint = MaterialTheme.colorScheme.error)
                        }
                    }
                    // context-window pie: green <50%, amber 50–80%, red >80%;
                    // tap for the breakdown (tokens, window size, session totals)
                    ctxUsage?.percent?.let { pctD ->
                        val pct = pctD.toFloat().coerceIn(0f, 100f)
                        val pieColor = when {
                            pct < 50f -> Color(0xFF4CAF50)
                            pct < 80f -> Color(0xFFFFC107)
                            else -> Color(0xFFF44336)
                        }
                        Box {
                            val trackColor = MaterialTheme.colorScheme.surfaceVariant
                            Box(
                                Modifier.size(34.dp).clip(CircleShape)
                                    .clickable { ctxMenu = true },
                                contentAlignment = Alignment.Center,
                            ) {
                                Canvas(Modifier.size(18.dp)) {
                                    val r = size.minDimension / 2f
                                    drawCircle(color = trackColor, radius = r)
                                    drawArc(
                                        color = pieColor,
                                        startAngle = -90f,
                                        sweepAngle = 360f * pct / 100f,
                                        useCenter = true,
                                    )
                                    drawCircle(color = pieColor, radius = r, style = Stroke(width = 1.5.dp.toPx()))
                                }
                            }
                            DropdownMenu(ctxMenu, { ctxMenu = false }) {
                                DropdownMenuItem(
                                    text = {
                                        Column {
                                            Text(
                                                "Context · ${pct.roundToInt()}% used",
                                                style = MaterialTheme.typography.titleSmall,
                                                fontWeight = FontWeight.Bold,
                                            )
                                            Text(
                                                "${fmtTok(ctxUsage?.tokens)} / ${fmtTok(ctxUsage?.contextWindow)} tokens",
                                                style = MaterialTheme.typography.bodyMedium,
                                            )
                                            ctxStats?.tokens?.let { t ->
                                                Spacer(Modifier.height(4.dp))
                                                Text(
                                                    "Session total: ${fmtTok(t.total)} tokens" +
                                                        (ctxStats?.cost?.let { " · \$%.2f".format(it) } ?: ""),
                                                    style = MaterialTheme.typography.labelMedium,
                                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                                )
                                            }
                                            if (pct >= 80f) {
                                                Spacer(Modifier.height(4.dp))
                                                Text(
                                                    "Getting full — consider compacting",
                                                    style = MaterialTheme.typography.labelMedium,
                                                    color = MaterialTheme.colorScheme.error,
                                                )
                                            }
                                        }
                                    },
                                    onClick = { ctxMenu = false },
                                )
                                DropdownMenuItem(
                                    text = { Text("Compact now") },
                                    leadingIcon = {
                                        Icon(Icons.Filled.Build, null,
                                            tint = MaterialTheme.colorScheme.primary)
                                    },
                                    enabled = !sending,
                                    onClick = {
                                        ctxMenu = false
                                        submit("/compact")
                                    },
                                )
                            }
                        }
                    }
                    Box {
                        IconButton(onClick = { menuOpen = true }) { Icon(Icons.Filled.MoreVert, "More") }
                        DropdownMenu(menuOpen, { menuOpen = false }) {
                            DropdownMenuItem(
                                text = { Text("Model…") },
                                leadingIcon = { Icon(Icons.Filled.AutoAwesome, null) },
                                onClick = { menuOpen = false; modelsOpen = true },
                            )
                            DropdownMenuItem(
                                text = { Text("Convert to hosted") },
                                leadingIcon = { Icon(Icons.Filled.Bolt, null) },
                                enabled = session?.mode == "attached" && !sending,
                                onClick = { menuOpen = false; convertConfirm = true },
                            )
                            DropdownMenuItem(
                                text = { Text("Rename…") },
                                onClick = {
                                    menuOpen = false
                                    renameText = session?.name ?: ""
                                    renameOpen = true
                                },
                                leadingIcon = { Icon(Icons.Filled.Edit, null) }
                            )
                            DropdownMenuItem(
                                text = { Text(if (generating) "Generating…" else "Generate name") },
                                enabled = !generating,
                                onClick = {
                                    menuOpen = false
                                    generating = true
                                    scope.launch {
                                        try {
                                            session = api.generateName(sessionId)
                                        } catch (e: Exception) {
                                            error = "name generation failed: ${e.message}"
                                        }
                                        generating = false
                                    }
                                },
                                leadingIcon = { Icon(Icons.Filled.AutoAwesome, null) }
                            )
                            HorizontalDivider()
                            DropdownMenuItem(
                                text = { Text(if (renderMd) "View raw" else "Render markdown") },
                                onClick = {
                                    menuOpen = false
                                    renderMd = !renderMd
                                    PiduxRepo.setMdDefault(renderMd)
                                    scope.launch {
                                        context.dataStore.edit { it[dev.pidux.KEY_MD] = renderMd }
                                    }
                                },
                                leadingIcon = {
                                    Icon(Icons.Filled.VisibilityOff, null,
                                        tint = if (renderMd) MaterialTheme.colorScheme.primary
                                               else MaterialTheme.colorScheme.outline)
                                }
                            )
                            HorizontalDivider()
                            DropdownMenuItem(
                                text = { Text("Abort run") },
                                onClick = {
                                    menuOpen = false
                                    scope.launch { runCatching { api.abort(sessionId) } }
                                },
                                leadingIcon = { Icon(Icons.Filled.Stop, null) }
                            )
                            DropdownMenuItem(
                                text = { Text("Delete session") },
                                onClick = {
                                    menuOpen = false
                                    scope.launch {
                                        runCatching { api.deleteSession(sessionId, purge = true) }
                                        onBack()
                                    }
                                },
                                leadingIcon = { Icon(Icons.Filled.Delete, null) }
                            )
                        }
                    }
                }
            )
        }
    ) { pad ->
        Column(Modifier.fillMaxSize().padding(pad).imePadding()) {
            // widthIn BEFORE fillMaxWidth: the first size modifier in the
            // chain is the constraint the others obey — reversed, fill wins
            // and the column silently stays full-bleed on tablets
            Box(Modifier.weight(1f).align(Alignment.CenterHorizontally)
                .widthIn(max = colWidth).fillMaxWidth()) {
            LazyColumn(
                state = listState,
                reverseLayout = true,
                modifier = Modifier.fillMaxSize()
                    .background(hexOrNull(pal.background) ?: MaterialTheme.colorScheme.surface),
                contentPadding = PaddingValues(12.dp),
            ) {
                // declared first = rendered lowest (bottom) in reverseLayout
                if ((live && streaming == null) || runningCommand != null) item(key = "working") {
                    WorkingBubble(runningCommand?.let { "Running $it…" } ?: activityLabel)
                }
                streaming?.let { s ->
                    item(key = "stream") { Bubble(role = "assistant", text = s, streaming = true, maxWidth = bubbleMax) }
                }
                // Command feedback newest-last (closest to the composer);
                // asReversed so index 0 (oldest hint) sits highest.
                items(hints.asReversed()) { h -> HintBubble(h) }
                items(messages.asReversed(), key = { it.entryId }) { m ->
                    when (m.role) {
                        "toolResult" -> ToolBubble(m, api)
                        "custom", "model_change", "thinking_level_change" ->
                            CenterHint(m.text.ifBlank { m.role })
                        else -> Bubble(role = m.role, text = m.text, entry = m.entry,
                                       time = fmtClock(m.ts), sid = sessionId,
                                       api = api, onOpenFile = onOpenFile,
                                       pal = pal,
                                       maxWidth = bubbleMax,
                                       markdown = renderMd)
                    }
                }
                if (loadingOlder) item { CenterHint("Loading older…") }
                if (noMoreOlder && messages.isNotEmpty()) item { CenterHint("Beginning of session") }
                if (messages.isEmpty() && streaming == null && !live) item {
                    CenterHint(if (error != null) "Error: $error" else "No messages yet — send one below")
                }
            }

            // floating scroll-to-bottom button with "N new" badge
            androidx.compose.animation.AnimatedVisibility(
                visible = !nearBottom && messages.isNotEmpty(),
                enter = fadeIn(),
                exit = fadeOut(),
                modifier = Modifier.align(Alignment.BottomCenter).padding(bottom = 10.dp),
            ) {
                FilledIconButton(
                    onClick = {
                        pendingWhileScrolled = 0
                        scope.launch { listState.animateScrollToItem(0) }
                    },
                ) {
                    BadgedBox(
                        badge = {
                            if (pendingWhileScrolled > 0) {
                                Badge {
                                    Text(if (pendingWhileScrolled > 99) "99+" else "$pendingWhileScrolled")
                                }
                            }
                        }
                    ) { Icon(Icons.Filled.KeyboardArrowDown, "Scroll to bottom") }
                }
            }
            }

            HorizontalDivider()

            // transient feedback line (extension notifies, built-in command results)
            snackbar?.let { msg ->
                Surface(
                    color = MaterialTheme.colorScheme.surfaceContainerHigh,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 4.dp)
                        .clickable { snackbar = null },
                ) {
                    Row(Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically) {
                        Text(
                            msg,
                            style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 3, overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.weight(1f),
                        )
                    }
                }
            }

            // ── slash command palette: appears the moment the message starts
            // with "/" and filters live, covering extension commands, prompt
            // templates, skills, and built-ins with equal billing.
            val slashQuery = remember(input) {
                if (input.startsWith("/") && !input.contains(' ') && !input.contains('\n'))
                    input.substring(1).lowercase() else null
            }
            val slashMatches = remember(slashQuery, commands) {
                slashQuery?.let { q ->
                    commands.filter { it.name.lowercase().startsWith(q) }
                        .sortedBy { it.name.lowercase().indexOf(q) }
                        .take(8)
                } ?: emptyList()
            }
            if (slashMatches.isNotEmpty()) {
                Card(
                    Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 2.dp),
                    colors = CardDefaults.cardColors(
                        containerColor = MaterialTheme.colorScheme.surfaceContainerHigh),
                    shape = RoundedCornerShape(16.dp),
                ) {
                    Column {
                        slashMatches.forEach { c ->
                            Row(
                                Modifier.fillMaxWidth()
                                    .clickable { input = "/" + c.name + " " }
                                    .padding(horizontal = 12.dp, vertical = 7.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Icon(
                                    slashIcon(c.source), null,
                                    modifier = Modifier.size(16.dp),
                                    tint = slashTint(c.source),
                                )
                                Spacer(Modifier.width(10.dp))
                                Column(Modifier.weight(1f)) {
                                    Text(
                                        "/" + c.name,
                                        style = MaterialTheme.typography.bodyMedium,
                                        fontWeight = FontWeight.Medium,
                                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                                    )
                                    if (!c.description.isNullOrBlank()) {
                                        Text(
                                            c.description,
                                            style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            maxLines = 2, overflow = TextOverflow.Ellipsis,
                                        )
                                    }
                                }
                                Spacer(Modifier.width(8.dp))
                                Text(
                                    c.kindLabel + (c.scope?.let { " · $it" } ?: ""),
                                    style = MaterialTheme.typography.labelSmall,
                                    color = slashTint(c.source),
                                )
                            }
                        }
                    }
                }
            }

            // ── published component trees (extension UI + daemon cron list) ──
            if (components.isNotEmpty()) {
                Column(
                    Modifier.align(Alignment.CenterHorizontally).widthIn(max = colWidth).fillMaxWidth()
                        .heightIn(max = 300.dp)
                        .verticalScroll(rememberScrollState())
                        .padding(horizontal = 8.dp, vertical = 2.dp),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    components.forEach { c ->
                        ComponentCard(c) { action, value ->
                            scope.launch {
                                runCatching { api.componentAction(sessionId, c.id, action, value) }
                                    .onFailure { error = it.message }
                            }
                        }
                    }
                }
            }

            if (pendingImages.isNotEmpty() || pendingFiles.isNotEmpty()) {
                Row(
                    Modifier.fillMaxWidth().padding(horizontal = 12.dp),
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    pendingFiles.forEachIndexed { i, f ->
                        Surface(
                            color = MaterialTheme.colorScheme.surfaceVariant,
                            shape = RoundedCornerShape(10.dp),
                        ) {
                            Row(
                                Modifier.padding(horizontal = 8.dp, vertical = 6.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Icon(Icons.Filled.Description, null, modifier = Modifier.size(14.dp))
                                Spacer(Modifier.width(4.dp))
                                Text(f.name, style = MaterialTheme.typography.labelMedium,
                                    maxLines = 1, overflow = TextOverflow.Ellipsis,
                                    modifier = Modifier.widthIn(max = 120.dp))
                                Spacer(Modifier.width(2.dp))
                                Icon(
                                    Icons.Filled.Close, "remove file",
                                    modifier = Modifier.size(14.dp).clickable {
                                        pendingFiles = pendingFiles.filterIndexed { j, _ -> j != i }
                                    })
                            }
                        }
                    }
                    pendingImages.forEachIndexed { i, d ->
                        Box {
                            Image(
                                bitmap = d.preview, contentDescription = "pending image",
                                contentScale = ContentScale.Crop,
                                modifier = Modifier.size(54.dp).clip(RoundedCornerShape(10.dp)),
                            )
                            IconButton(
                                onClick = { pendingImages = pendingImages.filterIndexed { j, _ -> j != i } },
                                modifier = Modifier.align(Alignment.TopEnd).size(24.dp),
                            ) {
                                Icon(Icons.Filled.Close, "remove image",
                                    modifier = Modifier.size(14.dp))
                            }
                        }
                    }
                }
            }
            var addMenu by remember { mutableStateOf(false) }
            // Shared by the send button and Ctrl+Enter (external keyboards);
            // Enter alone stays "newline" because the composer is multi-line.
            fun sendComposer() {
                val text = input.trim()
                val imgs = pendingImages
                val fls = pendingFiles
                if ((text.isEmpty() && imgs.isEmpty() && fls.isEmpty()) || sending) return
                input = ""
                pendingImages = emptyList()
                pendingFiles = emptyList()
                submit(
                    text, fromComposer = true,
                    images = imgs.map { PiduxApi.PromptImage(it.mime, it.b64) },
                    files = fls.map { PiduxApi.PromptFile(it.name, it.b64) },
                    restoreDraft = imgs,
                    restoreFiles = fls,
                )
            }
            Row(
                Modifier.align(Alignment.CenterHorizontally).widthIn(max = colWidth).fillMaxWidth()
                    .padding(8.dp),
                verticalAlignment = Alignment.Bottom
            ) {
                // one affordance instead of three: photo, file and slash
                // commands live behind a plus menu
                Box {
                    IconButton(onClick = { addMenu = true }) {
                        Icon(Icons.Filled.Add, "Attach or command")
                    }
                    DropdownMenu(addMenu, { addMenu = false }) {
                        DropdownMenuItem(
                            text = { Text("Photo") },
                            leadingIcon = { Icon(Icons.Filled.Image, null) },
                            onClick = {
                                addMenu = false
                                imagePicker.launch(
                                    PickVisualMediaRequest(ActivityResultContracts.PickVisualMedia.ImageOnly))
                            },
                        )
                        DropdownMenuItem(
                            text = { Text("File") },
                            leadingIcon = { Icon(Icons.Filled.Description, null) },
                            onClick = {
                                addMenu = false
                                documentPicker.launch(arrayOf("*/*"))
                            },
                        )
                        DropdownMenuItem(
                            text = { Text("Open file…") },
                            leadingIcon = { Icon(Icons.Filled.Edit, null) },
                            onClick = {
                                addMenu = false
                                onOpenFile("")
                            },
                        )
                        DropdownMenuItem(
                            text = { Text("Slash command") },
                            leadingIcon = { Text("/", fontWeight = FontWeight.Bold) },
                            onClick = {
                                addMenu = false
                                input = if (!input.startsWith("/")) "/$input"
                                else input.removePrefix("/")
                            },
                        )
                    }
                }
                OutlinedTextField(
                    value = input,
                    onValueChange = { input = it },
                    modifier = Modifier.weight(1f).onFocusEvent { state ->
                        if (state.hasFocus && nearBottom) scope.launch { listState.animateScrollToItem(0) }
                    }.onPreviewKeyEvent { e ->
                        // external keyboards: Ctrl+Enter sends (the IME's own
                        // Enter must still insert newlines here)
                        if (e.type == KeyEventType.KeyDown && e.key == Key.Enter && e.isCtrlPressed) {
                            sendComposer(); true
                        } else false
                    },
                    placeholder = {
                        Text(heard ?: if (live) "Steer the agent…" else "Message…", maxLines = 1)
                    },
                    maxLines = 6,
                    shape = RoundedCornerShape(24.dp),
                )
                Spacer(Modifier.width(4.dp))
                IconButton(onClick = {
                    if (dictating || listening) {
                        dictating = false
                        recognizer.value?.cancel()
                        listening = false; heard = null
                    } else startDictation()
                }) {
                    Icon(Icons.Filled.Mic, "Dictate",
                        tint = if (listening) MaterialTheme.colorScheme.primary
                               else MaterialTheme.colorScheme.onSurfaceVariant)
                }
                Spacer(Modifier.width(4.dp))
                FilledIconButton(
                    enabled = !sending,
                    onClick = { sendComposer() },
                ) { Icon(Icons.AutoMirrored.Filled.Send, "Send") }
            }
            error?.let {
                Text(
                    it, color = MaterialTheme.colorScheme.error,
                    style = MaterialTheme.typography.labelSmall,
                    modifier = Modifier.padding(horizontal = 16.dp)
                )
            }
        }
    }

    if (modelsOpen) {
        var modelFilter by remember { mutableStateOf("") }
        var modelList by remember { mutableStateOf<List<AiModel>?>(null) }
        var modelErr by remember { mutableStateOf<String?>(null) }
        var curModel by remember { mutableStateOf<String?>(null) }
        LaunchedEffect(Unit) {
            try {
                val r = api.sessionModels(sessionId)
                // mirror the TUI /model list: scoped (enabled) set when set,
                // otherwise the full catalogue; current model first
                val base = when {
                    r.scoped.isNotEmpty() -> r.scoped
                    r.scopedPatterns.isNotEmpty() -> r.models.filter { m ->
                        r.scopedPatterns.any { p -> globMatch(p, m.full) || globMatch(p, m.id) }
                    }.ifEmpty { r.models }
                    else -> r.models
                }
                curModel = r.current?.full ?: session?.model
                modelList = base.sortedWith(
                    compareBy<AiModel> { if (it.full == curModel || it.id == curModel) 0 else 1 }
                        .thenBy { it.provider }.thenBy { it.label.lowercase() }
                )
            } catch (e: Exception) {
                modelErr = e.message
            }
        }
        AlertDialog(
            onDismissRequest = { modelsOpen = false },
            title = { Text("Switch model") },
            text = {
                Column(Modifier.fillMaxWidth()) {
                    OutlinedTextField(
                        value = modelFilter, onValueChange = { modelFilter = it },
                        placeholder = { Text("Filter models…") }, singleLine = true,
                        modifier = Modifier.fillMaxWidth(),
                    )
                    Spacer(Modifier.height(8.dp))
                    when {
                        modelErr != null -> Text(
                            "Model list unavailable: ${modelErr}",
                            color = MaterialTheme.colorScheme.error,
                            style = MaterialTheme.typography.bodyMedium,
                        )
                        modelList == null -> Text(
                            "Loading models…", style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    val shown = (modelList ?: emptyList()).filter {
                        modelFilter.isBlank() || it.full.contains(modelFilter, true) ||
                            it.label.contains(modelFilter, true)
                    }
                    if (modelList != null && shown.isEmpty()) {
                        Text(
                            "No models match.", style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    LazyColumn(Modifier.heightIn(max = 380.dp)) {
                        items(shown, key = { it.full }) { m ->
                            val isCur = m.full == curModel || m.id == curModel
                            Row(
                                Modifier.fillMaxWidth()
                                    .clip(RoundedCornerShape(10.dp))
                                    .clickable {
                                        modelsOpen = false
                                        scope.launch {
                                            runCatching { api.setModel(sessionId, m.provider, m.id) }
                                                .onSuccess {
                                                    snackbar = "Switched to ${m.label}"
                                                    runCatching { session = api.session(sessionId) }
                                                    refreshStats()
                                                }
                                                .onFailure { snackbar = "Model switch failed: ${it.message}" }
                                        }
                                    }
                                    .padding(horizontal = 8.dp, vertical = 10.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Column(Modifier.weight(1f)) {
                                    Text(
                                        m.label, style = MaterialTheme.typography.bodyLarge,
                                        fontWeight = if (isCur) FontWeight.Bold else FontWeight.Normal,
                                    )
                                    Text(
                                        m.full, style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                                    )
                                }
                                Spacer(Modifier.width(8.dp))
                                Column(horizontalAlignment = Alignment.End) {
                                    m.contextWindow?.let {
                                        Text(
                                            "${fmtTok(it)} ctx", style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                    m.cost?.let { c ->
                                        if (c.input != null && c.output != null) Text(
                                            "\$${fmtCost(c.input)}/\$${fmtCost(c.output)} /M",
                                            style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                }
                                if (isCur) {
                                    Spacer(Modifier.width(6.dp))
                                    Icon(
                                        Icons.Filled.Check, "current",
                                        tint = MaterialTheme.colorScheme.primary,
                                        modifier = Modifier.size(18.dp),
                                    )
                                }
                            }
                        }
                    }
                }
            },
            confirmButton = { TextButton(onClick = { modelsOpen = false }) { Text("Close") } },
        )
    }

    if (convertConfirm) {
        AlertDialog(
            onDismissRequest = { convertConfirm = false },
            title = { Text("Take over as hosted?") },
            text = {
                Text("pi in your terminal will quit and the daemon will relaunch this " +
                    "conversation as a hosted child it owns. History and files stay put; " +
                    "the session then survives terminal closes and restarts with the daemon. " +
                    "Needs the pi session files on the daemon's machine.")
            },
            confirmButton = {
                TextButton(onClick = {
                    convertConfirm = false
                    scope.launch {
                        try {
                            api.convertSession(sessionId)
                            session = api.session(sessionId)
                        } catch (e: Exception) {
                            error = e.message
                        }
                    }
                }) { Text("Convert") }
            },
            dismissButton = {
                TextButton(onClick = { convertConfirm = false }) { Text("Cancel") }
            },
        )
    }

    if (renameOpen) {
        AlertDialog(
            onDismissRequest = { renameOpen = false },
            title = { Text("Rename session") },
            text = {
                OutlinedTextField(
                    value = renameText,
                    onValueChange = { renameText = it },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
            },
            confirmButton = {
                TextButton(onClick = {
                    val n = renameText.trim()
                    if (n.isNotEmpty()) {
                        scope.launch {
                            try {
                                session = api.renameSession(sessionId, n)
                                renameOpen = false
                            } catch (e: Exception) {
                                error = e.message
                            }
                        }
                    }
                }) { Text("Rename") }
            },
            dismissButton = { TextButton(onClick = { renameOpen = false }) { Text("Cancel") } },
        )
    }

    // ── hosted-session extension dialogs (ctx.ui.select/confirm/input/editor
    // relayed as extension_ui_request; pi blocks until we POST /ui) ──
    uiReq?.let { req ->
        val dialogId = req["id"]?.jsonPrimitive?.contentOrNull
        val title = req["title"]?.jsonPrimitive?.contentOrNull ?: "Extension"
        val message = req["message"]?.jsonPrimitive?.contentOrNull
        val options = (req["options"] as? JsonArray)?.mapNotNull { it.jsonPrimitive.contentOrNull }
            ?: emptyList()

        fun answer(value: String? = null, confirmed: Boolean? = null, cancelled: Boolean = false) {
            uiReq = null
            if (dialogId == null) return
            scope.launch {
                try {
                    api.uiRespond(sessionId, dialogId, value, confirmed, cancelled)
                } catch (e: Exception) {
                    error = e.message
                }
            }
        }

        when (req["method"]?.jsonPrimitive?.contentOrNull) {
            "select" -> AlertDialog(
                onDismissRequest = { answer(cancelled = true) },
                title = { Text(title) },
                text = {
                    Column {
                        options.forEach { opt ->
                            TextButton(
                                onClick = { answer(value = opt) },
                                modifier = Modifier.fillMaxWidth().padding(vertical = 2.dp),
                            ) { Text(opt) }
                        }
                    }
                },
                confirmButton = {},
                dismissButton = { TextButton(onClick = { answer(cancelled = true) }) { Text("Cancel") } },
            )
            "confirm" -> AlertDialog(
                onDismissRequest = { answer(confirmed = false) },
                title = { Text(title) },
                text = { message?.let { Text(it) } },
                confirmButton = { TextButton(onClick = { answer(confirmed = true) }) { Text("Yes") } },
                dismissButton = { TextButton(onClick = { answer(confirmed = false) }) { Text("No") } },
            )
            "input" -> AlertDialog(
                onDismissRequest = { answer(cancelled = true) },
                title = { Text(title) },
                text = {
                    OutlinedTextField(
                        value = uiText,
                        onValueChange = { uiText = it },
                        singleLine = true,
                        placeholder = { req["placeholder"]?.jsonPrimitive?.contentOrNull?.let { Text(it) } },
                        modifier = Modifier.fillMaxWidth(),
                    )
                },
                confirmButton = { TextButton(onClick = { answer(value = uiText) }) { Text("Send") } },
                dismissButton = { TextButton(onClick = { answer(cancelled = true) }) { Text("Cancel") } },
            )
            "editor" -> AlertDialog(
                onDismissRequest = { answer(cancelled = true) },
                title = { Text(title) },
                text = {
                    OutlinedTextField(
                        value = uiText,
                        onValueChange = { uiText = it },
                        minLines = 6,
                        modifier = Modifier.fillMaxWidth(),
                    )
                },
                confirmButton = { TextButton(onClick = { answer(value = uiText) }) { Text("Send") } },
                dismissButton = { TextButton(onClick = { answer(cancelled = true) }) { Text("Cancel") } },
            )
            else -> uiReq = null
        }
    }
}

@Composable
private fun CenterHint(text: String) {
    Box(Modifier.fillMaxWidth().padding(vertical = 8.dp), contentAlignment = Alignment.Center) {
        Text(
            text, style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.outline,
            fontStyle = FontStyle.Italic
        )
    }
}

/** A picked + downscaled image waiting in the composer (base64 is the
 *  wire payload, preview the thumbnail bitmap). */
private class DraftImage(
    val mime: String,
    val b64: String,
    val preview: ImageBitmap,
)

/** A picked file waiting in the composer. */
private class DraftFile(
    val name: String,
    val b64: String,
    val size: Int,
)

/** The daemon's attachment marker line, appended to prompts carrying
 *  files; clients strip it and render chips instead. */
private val AttachMarkerRe =
    Regex("^\\[pidux attachments\\]: (.*) \u2014 saved in the working directory.*$")

/** Split a message's text into attachment names + text without the
 *  marker line. */
private fun splitAttachments(text: String): Pair<List<String>, String> {
    val lines = text.lines()
    val idx = lines.indexOfLast { AttachMarkerRe.matches(it.trim()) }
    if (idx < 0) return emptyList<String>() to text
    val names = AttachMarkerRe.find(lines[idx].trim())!!.groupValues[1]
        .split(",").map { it.trim() }.filter { it.isNotEmpty() }
    val cleaned = lines.filterIndexed { i, _ -> i != idx }.joinToString("\n").trim()
    return names to cleaned
}

/** Assistant/user bubble. Tool calls (if any) render as chips inside the assistant bubble. */
@Composable
private fun Bubble(role: String, text: String, streaming: Boolean = false,
                   time: String = "",
                   sid: String = "",
                   markdown: Boolean = false,
                   maxWidth: Dp = 340.dp,
                   pal: PiduxRepo.ChatPalette = PiduxRepo.ChatPalette(),
                   api: PiduxApi? = null,
                   onOpenFile: ((String) -> Unit)? = null,
                   entry: kotlinx.serialization.json.JsonElement? = null) {
    val calls = if (role == "assistant" && !streaming) toolCallsOf(entry) else emptyList()
    val images = if (!streaming && api != null) imagesOf(entry) else emptyList()
    val (files, textNoMarker) = splitAttachments(text)
    var shown = textNoMarker.trim()
    if (images.isNotEmpty()) {
        // the extractText placeholder would render as literal ⟨image⟩ next
        // to the actual pixels — the images replace it, not decorate it
        shown = shown.lines().filterNot { it.trim() == "⟨image⟩" }.joinToString("\n").trim()
    }
    if (shown.isBlank() && !streaming && calls.isEmpty() && images.isEmpty() && files.isEmpty()) return
    var viewer by remember { mutableStateOf<Pair<ImageBitmap, MsgImage>?>(null) }
    val decoded = remember { mutableMapOf<String, ImageBitmap>() }
    val user = role == "user"
    val ttsCfg by PiduxRepo.tts.collectAsState()
    val spoken = if (!user && !streaming) Tts.plain(textNoMarker) else ""
    // Display options overrides; text foreground adapts to the chosen
    // bubble color so custom colors stay readable.
    val custom = hexOrNull(if (user) pal.userBubble else pal.asstBubble)
    val bubColor = custom
        ?: (if (user) MaterialTheme.colorScheme.primary
            else MaterialTheme.colorScheme.surfaceVariant)
    val bubContent = custom?.let { contentOn(it) }
        ?: (if (user) MaterialTheme.colorScheme.onPrimary
            else MaterialTheme.colorScheme.onSurfaceVariant)
    Row(
        Modifier.fillMaxWidth().padding(vertical = 3.dp),
        horizontalArrangement = if (user) Arrangement.End else Arrangement.Start
    ) {
        Surface(
            color = bubColor,
            contentColor = bubContent,
            shape = RoundedCornerShape(
                topStart = 18.dp, topEnd = 18.dp,
                bottomStart = if (user) 18.dp else 4.dp,
                bottomEnd = if (user) 4.dp else 18.dp,
            ),
            modifier = Modifier.widthIn(max = maxWidth),
        ) {
            Column(Modifier.padding(horizontal = 12.dp, vertical = 8.dp)) {
                if (!user) {
                    Text(
                        role,
                        style = MaterialTheme.typography.labelSmall,
                        fontWeight = FontWeight.SemiBold,
                        color = MaterialTheme.colorScheme.primary,
                        lineHeight = MaterialTheme.typography.labelSmall.lineHeight,
                    )
                }
                if (shown.isNotBlank()) {
                    if (markdown && !streaming) {
                        Column(Modifier.padding(vertical = 2.dp)) {
                            MessageContent(
                                shown,
                                color = bubContent,
                                // Display options override first; the default user
                                // bubble link uses a lighter tint than the theme
                                // primary to stay readable on blue
                                linkColor = (if (user) hexOrNull(pal.userLink) else hexOrNull(pal.asstLink))
                                            ?: if (user) Color(0xFFA8C7FA)
                                               else MaterialTheme.colorScheme.primary,
                            )
                        }
                    } else {
                        SelectableText(
                            shown,
                            color = bubContent,
                        )
                    }
                }
                if (files.isNotEmpty()) {
                    Row(
                        Modifier.padding(vertical = 4.dp),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        files.forEach { name ->
                            Surface(
                                color = if (user) MaterialTheme.colorScheme.primaryContainer
                                else MaterialTheme.colorScheme.surfaceContainerHigh,
                                shape = RoundedCornerShape(8.dp),
                            ) {
                                Row(
                                    Modifier
                                        .padding(horizontal = 8.dp, vertical = 5.dp)
                                        .then(
                                            if (user && onOpenFile != null)
                                                Modifier.clickable { onOpenFile(name) }
                                            else Modifier
                                        ),
                                    verticalAlignment = Alignment.CenterVertically,
                                ) {
                                    Icon(Icons.Filled.Description, null, modifier = Modifier.size(13.dp))
                                    Spacer(Modifier.width(4.dp))
                                    Text(name, style = MaterialTheme.typography.labelMedium,
                                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                                        modifier = Modifier.widthIn(max = 180.dp))
                                }
                            }
                        }
                    }
                }
                if (images.isNotEmpty() && api != null) {
                    Row(
                        Modifier.padding(vertical = 4.dp),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        images.forEach { im ->
                            val key = im.url ?: ("b64:" + (im.data?.hashCode() ?: 0))
                            AttachedImage(im, api,
                                onDecoded = { decoded[key] = it },
                                onClick = { decoded[key]?.let { viewer = it to im } })
                        }
                    }
                    viewer?.let { (b, im) -> ImageViewer(b, { viewer = null }, im, api) }
                }
                calls.forEach { ToolCallChip(it) }
                if (streaming) {
                    Text("▍", color = MaterialTheme.colorScheme.primary)
                }
                // Footer: timestamp left, speaker right (TTS is a voice
                // affordance for the agent side only).
                if (time.isNotBlank() || (!user && !streaming && spoken.isNotBlank() && ttsCfg.usable)) {
                    Row(
                        Modifier.fillMaxWidth().padding(top = 2.dp),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            time,
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.65f),
                        )
                        if (!user && !streaming && spoken.isNotBlank() && ttsCfg.usable) {
                            SpeakerButton(spoken, ttsCfg, bubContent, sid, api)
                        }
                    }
                }
            }
        }
    }
}

/** Speaker control in the assistant bubble footer: tap to hear the reply
 *  (fetched from the daemon's speech engine, or replayed from the local
 *  cache), tap again to stop. All the heavy lifting — narration rewrite,
 *  chunking, stitching, upstream calls — happens in the daemon. */
@Composable
private fun SpeakerButton(spoken: String, cfg: PiduxRepo.TtsConfig, tint: Color,
                          sid: String, api: PiduxApi?) {
    val ctx = androidx.compose.ui.platform.LocalContext.current
    val scope = rememberCoroutineScope()
    val k = Tts.key(spoken, cfg.speed)
    val isPlaying = Tts.playing.value == k
    val isBusy = Tts.busy.value == k
    Box(
        Modifier.size(34.dp).clip(CircleShape)
            .clickable {
                if (isPlaying) { Tts.stop(); return@clickable }
                val a = api ?: return@clickable
                scope.launch {
                    Tts.busy.value = k
                    try {
                        val speed = cfg.speed.takeIf { it > 0f && it != 1f }
                        val f = Tts.cacheGet(ctx, k, sid) ?: run {
                            val bytes = a.ttsSpeak(spoken, speed)
                            bytes?.let { Tts.store(ctx, k, sid, it) }
                        }
                        when {
                            f == null -> android.widget.Toast.makeText(ctx,
                                "TTS failed — is speech enabled on the server? (Settings → Voice)",
                                android.widget.Toast.LENGTH_LONG).show()
                            !Tts.play(k, f) -> android.widget.Toast.makeText(ctx,
                                "TTS audio couldn't be played",
                                android.widget.Toast.LENGTH_SHORT).show()
                        }
                    } finally {
                        // never leave a button spinning on a dead coroutine
                        Tts.busy.value = null
                    }
                }
            },
        contentAlignment = Alignment.Center,
    ) {
        when {
            isBusy -> CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp,
                color = tint)
            isPlaying -> Icon(Icons.Filled.Stop, "Stop", Modifier.size(18.dp), tint = tint)
            else -> Icon(Icons.Filled.VolumeUp, "Listen", Modifier.size(18.dp), tint = tint)
        }
    }
}

/** Compact chip for a tool call made by the assistant; expands to show arguments. */
@Composable
private fun ToolCallChip(call: ToolCall) {
    var expanded by remember(call.name + call.args.take(32)) { mutableStateOf(false) }
    Surface(
        color = MaterialTheme.colorScheme.primary.copy(alpha = 0.08f),
        shape = RoundedCornerShape(10.dp),
        modifier = Modifier
            .fillMaxWidth()
            .padding(top = 6.dp)
            .clickable { expanded = !expanded },
    ) {
        Column(Modifier.padding(horizontal = 10.dp, vertical = 5.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Icon(
                    Icons.Filled.Build, null,
                    modifier = Modifier.size(13.dp),
                    tint = MaterialTheme.colorScheme.primary
                )
                Spacer(Modifier.width(6.dp))
                Text(
                    call.name,
                    style = MaterialTheme.typography.labelSmall,
                    fontWeight = FontWeight.SemiBold,
                    color = MaterialTheme.colorScheme.primary,
                )
                Spacer(Modifier.width(6.dp))
                if (!expanded) {
                    Text(
                        call.args.replace('\n', ' '),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f, fill = false),
                    )
                } else {
                    Text("args ▾", style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.outline)
                }
            }
            if (expanded && call.args.isNotBlank()) {
                Spacer(Modifier.height(3.dp))
                SelectableText(
                    call.args,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    textSizeSp = 12f,
                    monospace = true,
                )
            }
        }
    }
}

/** Collapsible tool-result bubble with error state. */
@Composable
private fun ToolBubble(m: ChatMessage, api: PiduxApi? = null) {
    var expanded by remember(m.entryId) { mutableStateOf(false) }
    val name = toolNameOf(m.entry).ifBlank { "tool" }
    val failed = isErrorOf(m.entry)
    val preview = m.text.trim().lineSequence().firstOrNull()?.take(80) ?: ""
    // A read tool on an image returns it as an image block (blob extracted
    // to the daemon's attachment store). Show a small thumbnail inline so
    // the person can actually see what the agent saw; tap opens full size.
    val imgs = if (api != null && !failed) imagesOf(m.entry) else emptyList()
    var viewer by remember(m.entryId) { mutableStateOf<Pair<ImageBitmap, MsgImage>?>(null) }
    val decoded = remember(m.entryId) { mutableMapOf<String, ImageBitmap>() }
    Row(
        Modifier.fillMaxWidth().padding(vertical = 2.dp),
        horizontalArrangement = Arrangement.Start
    ) {
        Surface(
            color = if (failed) MaterialTheme.colorScheme.errorContainer.copy(alpha = 0.45f)
            else MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.45f),
            shape = RoundedCornerShape(12.dp),
            modifier = Modifier
                .widthIn(max = 360.dp)
                .border(
                    width = if (failed) 1.dp else 0.dp,
                    color = if (failed) MaterialTheme.colorScheme.error.copy(alpha = 0.6f) else Color.Transparent,
                    shape = RoundedCornerShape(12.dp),
                )
                .clickable { expanded = !expanded },
        ) {
            Column(Modifier.padding(horizontal = 12.dp, vertical = 6.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        "⚙ $name",
                        style = MaterialTheme.typography.labelSmall,
                        fontWeight = if (failed) FontWeight.Bold else FontWeight.Normal,
                        color = if (failed) MaterialTheme.colorScheme.error
                        else MaterialTheme.colorScheme.outline
                    )
                    if (!expanded && preview.isNotBlank()) {
                        Spacer(Modifier.width(8.dp))
                        Text(
                            preview,
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1, overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.weight(1f, fill = false),
                        )
                    }
                    Spacer(Modifier.width(6.dp))
                    Text(
                        if (expanded) "▾" else "▸",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.outline
                    )
                }
                if (expanded) {
                    Spacer(Modifier.height(3.dp))
                    SelectableText(
                        m.text.trim().take(4000).ifBlank { "(no output)" },
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        textSizeSp = 12f,
                        monospace = true,
                    )
                }
                if (imgs.isNotEmpty()) {
                    Spacer(Modifier.height(4.dp))
                    Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        imgs.forEachIndexed { i, im ->
                            val key = (im.url ?: "") + ":" + i
                            AttachedImage(im, api!!,
                                onDecoded = { decoded[key] = it },
                                onClick = { decoded[key]?.let { viewer = it to im } },
                                w = 140.dp, h = 100.dp)
                        }
                    }
                    viewer?.let { (b, im) -> ImageViewer(b, { viewer = null }, im, api) }
                }
                val clock = fmtClock(m.ts)
                if (clock.isNotBlank()) {
                    Text(
                        clock,
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.outline.copy(alpha = 0.6f),
                        modifier = Modifier.align(Alignment.End),
                    )
                }
            }
        }
    }
}

/** Compact token count for the context tooltip: 12.3k / 1.2M. */
private fun fmtTok(n: Long?): String = when {
    n == null -> "?"
    n >= 1_000_000 -> String.format("%.1fM", n / 1e6)
    n >= 1_000 -> String.format("%.1fk", n / 1e3)
    else -> n.toString()
}

/** USD-per-M token cost without trailing noise: 3, 15, 0.3. */
private fun fmtCost(d: Double): String =
    if (d == d.toLong().toDouble()) d.toLong().toString() else String.format("%.2f", d)

/** pi's enabledModels minimatch, pared to what settings actually use:
 *  "*"/"?" wildcards against "provider/modelId" or a bare "modelId". */
private fun globMatch(pattern: String, value: String): Boolean {
    val rx = Regex(
        "^" + Regex.escape(pattern.trim()).replace("\\*", ".*").replace("\\?", ".") + "$",
        RegexOption.IGNORE_CASE,
    )
    return rx.matches(value)
}

/** "Agent is working" bubble with animated dots; label overrides the text
 *  (e.g. "Running /compact…" while a slash command blocks the request). */
@Composable
private fun WorkingBubble(label: String? = null) {
    Row(
        Modifier.fillMaxWidth().padding(vertical = 3.dp),
        horizontalArrangement = Arrangement.Start
    ) {
        Surface(
            color = MaterialTheme.colorScheme.surfaceVariant,
            shape = RoundedCornerShape(18.dp, 18.dp, 4.dp, 18.dp),
        ) {
            Row(
                Modifier.padding(horizontal = 14.dp, vertical = 12.dp),
                verticalAlignment = Alignment.CenterVertically
            ) {
                WorkingDots(color = MaterialTheme.colorScheme.primary, size = 7.dp)
                Spacer(Modifier.width(8.dp))
                Text(
                    label ?: "working…",
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant
                )
            }
        }
    }
}

@Composable
private fun WorkingDots(color: Color, size: androidx.compose.ui.unit.Dp = 5.dp) {
    val transition = rememberInfiniteTransition(label = "dots")
    Row(verticalAlignment = Alignment.CenterVertically,
        modifier = Modifier.padding(end = 4.dp)) {
        repeat(3) { i ->
            val alpha by transition.animateFloat(
                initialValue = 0.25f,
                targetValue = 1f,
                animationSpec = infiniteRepeatable(
                    animation = tween(500, i * 180, androidx.compose.animation.core.EaseInOut),
                    repeatMode = RepeatMode.Reverse,
                ),
                label = "dot$i",
            )
            Box(
                Modifier
                    .padding(horizontal = 1.5.dp)
                    .size(size)
                    .clip(CircleShape)
                    .background(color.copy(alpha = alpha))
            )
        }
    }
}

// ── slash command palette helpers ──────────────────────────────────────────

/** Distinct icon per command flavor so extensions, templates, skills, and
 *  built-ins all read as first-class citizens in the palette. */
@Composable
private fun slashIcon(source: String) = when (source) {
    "skill" -> Icons.Filled.Bolt
    "prompt" -> Icons.Filled.Description
    "builtin" -> Icons.Filled.Settings
    else -> Icons.Filled.Build // extension
}

@Composable
private fun slashTint(source: String) = when (source) {
    "skill" -> MaterialTheme.colorScheme.tertiary
    "prompt" -> MaterialTheme.colorScheme.secondary
    "builtin" -> MaterialTheme.colorScheme.outline
    else -> MaterialTheme.colorScheme.primary // extension
}

/** Human summary of a daemon-executed built-in command result (/compact,
 *  /model, /thinking, /clone, /session → compact/set_model/… RPC data). */
private fun builtinFeedback(text: String, data: JsonObject?): String {
    val name = text.trim().removePrefix("/").substringBefore(' ').lowercase()
    val d = data ?: return "Ran /$name"
    fun str(vararg path: String): String? {
        var cur: kotlinx.serialization.json.JsonElement? = d
        for (k in path) cur = (cur as? JsonObject)?.get(k)
        return cur?.jsonPrimitive?.contentOrNull
    }
    return when (name) {
        "compact" -> {
            val before = str("tokensBefore")
            val after = str("estimatedTokensAfter")
            if (before != null && after != null) "Compacted $before → ~$after tokens"
            else "Context compacted"
        }
        "model" -> "Model set to ${str("id") ?: str("name") ?: "?"}"
        "thinking" -> "Thinking level set"
        "clone" -> if (d["cancelled"]?.jsonPrimitive?.contentOrNull == "true") "Clone cancelled" else "Session cloned"
        "session" -> {
            val total = str("tokens", "total")
            val cost = str("cost")
            val ctx = str("contextUsage", "percent")
            listOfNotNull(
                total?.let { "${it.toIntOrNull()?.let { n -> "%,d".format(n) } ?: it} tokens" },
                cost?.let { "\$$it" },
                ctx?.let { "context ${it}%" },
            ).joinToString(" · ").ifBlank { "Session stats" }
        }
        else -> "Ran /$name"
    }
}

/** Persistent command-feedback bubble: extension ctx.ui.notify content and
 * built-in command results live here (toasts flash; help shouldn't). */
@Composable
private fun HintBubble(text: String) {
    Card(
        Modifier.fillMaxWidth().padding(vertical = 3.dp),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceContainerHigh),
        shape = RoundedCornerShape(14.dp),
    ) {
        Column(Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
               verticalArrangement = Arrangement.spacedBy(2.dp)) {
            Text("pidux", style = MaterialTheme.typography.labelSmall,
                 color = MaterialTheme.colorScheme.primary, fontWeight = FontWeight.SemiBold)
            Text(text, style = MaterialTheme.typography.bodyMedium,
                 color = MaterialTheme.colorScheme.onSurface)
        }
    }
}

// ── generic component renderer (docs/COMPONENTS.md) ──────────────────────
//
// Renders declarative JSON trees published by extensions (or the daemon
// itself, e.g. the cron list) into the chat. Unknown node types degrade to
// their `text` fallback, so new vocabulary can ship without an app release.

private fun JsonObject.strField(key: String): String? = this[key]?.jsonPrimitive?.contentOrNull

/** jsonObjectOrNull equivalent kept local — the pinned kotlinx-serialization
 * in the compose BOM predates the official extension. */
private val JsonElement?.asObj: JsonObject?
    get() = this as? JsonObject

/** Compact tonal pill for button-row nodes. Material's Button widgets
 * enforce a 48dp touch target + outline, which swamps dense component
 * rows (e.g. the cron list's run/on/off/rm per row); this keeps the row
 * height text-sized while staying comfortably tappable. */
@Composable
private fun MiniButton(label: String, destructive: Boolean, onClick: () -> Unit) {
    val bg = if (destructive) MaterialTheme.colorScheme.error.copy(alpha = 0.12f)
             else MaterialTheme.colorScheme.primary.copy(alpha = 0.12f)
    val fg = if (destructive) MaterialTheme.colorScheme.error
             else MaterialTheme.colorScheme.primary
    Box(
        Modifier
            .clip(RoundedCornerShape(8.dp))
            .background(bg)
            .clickable(onClick = onClick)
            .padding(horizontal = 10.dp, vertical = 5.dp),
        contentAlignment = Alignment.Center,
    ) {
        Text(
            label,
            style = MaterialTheme.typography.labelMedium,
            fontWeight = FontWeight.Medium,
            color = fg,
            maxLines = 1,
            overflow = androidx.compose.ui.text.style.TextOverflow.Clip,
        )
    }
}

@Composable
private fun ComponentCard(c: UIComponent, onAction: (action: String, value: String) -> Unit) {
    val root = c.tree.asObj
    Card(
        Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceContainerHigh),
        shape = RoundedCornerShape(16.dp),
    ) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            // The root card node renders its own title inside NodeView; only
            // add an outer one when the tree wouldn't otherwise show a title
            // (otherwise "Scheduled jobs" shows up twice).
            val rootTitle = root?.strField("title")
            if (!(root?.strField("type") == "card" && !rootTitle.isNullOrBlank())) {
                val title = rootTitle ?: c.title
                if (!title.isNullOrBlank()) {
                    Text(title, style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.SemiBold)
                }
            }
            if (root != null) NodeView(root, onAction) else Text(c.id)
        }
    }
}

@Composable
@OptIn(androidx.compose.foundation.layout.ExperimentalLayoutApi::class)
private fun NodeView(node: JsonObject, onAction: (String, String) -> Unit, depth: Int = 0) {
    if (depth > 6) return // never follow a published tree too deep
    val type = node.strField("type")
    val fallback = node.strField("text")
    when (type) {
            "text" -> {
                val style = node.strField("style")
                Text(
                    fallback ?: "",
                    style = if (style == "title") MaterialTheme.typography.titleMedium
                            else MaterialTheme.typography.bodyMedium,
                    color = if (style == "muted") MaterialTheme.colorScheme.onSurfaceVariant
                            else MaterialTheme.colorScheme.onSurface,
                    fontFamily = if (style == "mono") FontFamily.Monospace else null,
                    fontWeight = if (style == "title") FontWeight.SemiBold else null,
                )
            }
            "card" -> Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                node.strField("title")?.takeIf { it.isNotBlank() }?.let {
                    Text(it, style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.SemiBold)
                }
                ChildNodes(node, "children", onAction, depth)
            }
            // FlowRow, not Row: a long text child must not squeeze the
            // button-row into per-character wraps (the "r/u/n" bug).
            "row" -> FlowRow(
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalArrangement = Arrangement.spacedBy(4.dp),
            ) { ChildNodes(node, "children", onAction, depth) }
            "list" -> {
                val ordered = node["ordered"]?.jsonPrimitive?.booleanOrNull == true
                Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    (node["items"] as? JsonArray)?.forEachIndexed { i, item ->
                        val o = item.asObj ?: return@forEachIndexed
                        Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                            if (ordered) Text("${i + 1}.", style = MaterialTheme.typography.bodyMedium)
                            NodeView(o, onAction, depth + 1)
                        }
                    }
                }
            }
            "checkbox-list" -> {
                val items = (node["items"] as? JsonArray)?.mapNotNull { it.asObj } ?: emptyList()
                val done = items.count { it["done"]?.jsonPrimitive?.booleanOrNull == true }
                Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    items.forEach { item ->
                        val checked = item["done"]?.jsonPrimitive?.booleanOrNull == true
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                        ) {
                            Checkbox(
                                checked = checked, onCheckedChange = null,
                                modifier = Modifier.scale(0.72f),
                            )
                            Column(Modifier.weight(1f)) {
                                Text(
                                    item.strField("label") ?: "",
                                    textDecoration = if (checked) TextDecoration.LineThrough else null,
                                )
                                item.strField("note")?.let {
                                    Text(it, style = MaterialTheme.typography.labelSmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                                }
                            }
                        }
                    }
                    if (items.isNotEmpty()) {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                        ) {
                            Text("$done/${items.size}", style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                            LinearProgressIndicator(
                                progress = { done.toFloat() / items.size },
                                modifier = Modifier.weight(1f).height(6.dp).clip(RoundedCornerShape(3.dp)),
                            )
                        }
                    }
                }
            }
            "progress" -> {
                val v = node["value"]?.jsonPrimitive?.doubleOrNull ?: 0.0
                val m = node["max"]?.jsonPrimitive?.doubleOrNull ?: 1.0
                Column {
                    node.strField("label")?.let { Text(it, style = MaterialTheme.typography.labelMedium) }
                    LinearProgressIndicator(
                        progress = { if (m <= 0) 0f else (v / m).toFloat().coerceIn(0f, 1f) },
                        modifier = Modifier.fillMaxWidth().height(8.dp).clip(RoundedCornerShape(4.dp)),
                    )
                }
            }
            "status-chip" -> {
                val tone = node.strField("tone") ?: "muted"
                val bg: Color
                val fg: Color
                when (tone) {
                    "ok" -> { bg = Color(0x332E7D32); fg = Color(0xFF81C784) }
                    "warn" -> { bg = Color(0x33EF6C00); fg = Color(0xFFFFB74D) }
                    "error" -> { bg = Color(0x33C62828); fg = Color(0xFFEF5350) }
                    "info" -> { bg = MaterialTheme.colorScheme.primary.copy(alpha = 0.15f)
                                fg = MaterialTheme.colorScheme.primary }
                    else -> { bg = MaterialTheme.colorScheme.surfaceVariant
                              fg = MaterialTheme.colorScheme.onSurfaceVariant }
                }
                Surface(color = bg, contentColor = fg, shape = RoundedCornerShape(999.dp)) {
                    Text(fallback ?: "", Modifier.padding(horizontal = 10.dp, vertical = 3.dp),
                        style = MaterialTheme.typography.labelSmall)
                }
            }
            "kv-grid" -> Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                (node["rows"] as? JsonArray)?.forEach { r ->
                    val a = r as? JsonArray
                    val k = a?.getOrNull(0)?.jsonPrimitive?.contentOrNull ?: ""
                    val v = a?.getOrNull(1)?.jsonPrimitive?.contentOrNull ?: ""
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        Text(k, style = MaterialTheme.typography.bodyMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.widthIn(max = 150.dp))
                        Text(v, style = MaterialTheme.typography.bodyMedium,
                            modifier = Modifier.weight(1f))
                    }
                }
            }
            "button-row" -> Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                (node["buttons"] as? JsonArray)?.forEach { b ->
                    val o = b.asObj ?: return@forEach
                    MiniButton(
                        label = o.strField("label") ?: o.strField("action") ?: "",
                        destructive = o.strField("tone") == "error",
                        onClick = { onAction(o.strField("action") ?: "", o.strField("value") ?: "") },
                    )
                }
            }
            "thread" -> {
                var open by remember(node.strField("title")) {
                    mutableStateOf(node["collapsed"]?.jsonPrimitive?.booleanOrNull != true)
                }
                Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    Row(
                        Modifier.fillMaxWidth().clickable { open = !open },
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(if (open) "▾" else "▸", style = MaterialTheme.typography.labelMedium)
                        Text(node.strField("title") ?: "thread",
                            style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.Medium,
                            modifier = Modifier.weight(1f))
                        // Close the card. The daemon remembers this exact tree,
                        // so a repaint or reconnect of the same content leaves
                        // it gone; changed content earns its way back. Hidden
                        // while a run is live ("live": true) — a progress card
                        // you cannot see is worse than a card you wanted gone.
                        if (node["live"]?.jsonPrimitive?.booleanOrNull != true) {
                            Icon(
                                Icons.Default.Close, "Close",
                                tint = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.size(18.dp).clip(RoundedCornerShape(9.dp))
                                    .clickable { onAction("dismiss", "") },
                            )
                        }
                    }
                    if (open) ChildNodes(node, "children", onAction, depth)
                }
            }
            "tabs" -> {
                val tabs = (node["tabs"] as? JsonArray)?.mapNotNull { it.asObj } ?: emptyList()
                var sel by remember(node.strField("title")) { mutableStateOf(0) }
                Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                        tabs.forEachIndexed { i, t ->
                            Text(
                                t.strField("label") ?: "Tab ${i + 1}",
                                style = MaterialTheme.typography.labelLarge,
                                color = if (sel == i) MaterialTheme.colorScheme.primary
                                        else MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier
                                    .clip(RoundedCornerShape(10.dp))
                                    .clickable { sel = i }
                                    .padding(horizontal = 10.dp, vertical = 4.dp),
                            )
                        }
                    }
                    tabs.getOrNull(sel)?.let { ChildNodes(it, "children", onAction, depth) }
                }
            }
            "divider" -> HorizontalDivider()
            // forward-compat: unknown types (and trees missing a type) fall
            // back to whatever text they carry — a node without a renderer
            // must still say something.
            else -> if (!fallback.isNullOrBlank()) Text(fallback)
        }
}

@Composable
private fun ChildNodes(node: JsonObject, key: String, onAction: (String, String) -> Unit, depth: Int) {
    (node[key] as? JsonArray)?.forEach { ch ->
        ch.asObj?.let { NodeView(it, onAction, depth + 1) }
    }
}
