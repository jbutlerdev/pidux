package dev.pidux.ui

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.CallEnd
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Mic
import androidx.compose.material.icons.filled.MicOff
import androidx.compose.material.icons.filled.VolumeOff
import androidx.compose.material.icons.filled.VolumeUp
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.scale
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.pidux.api.PiduxApi
import dev.pidux.repo.PiduxRepo
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/**
 * Voice call with an agent — the phone-call model:
 *
 *  - call an EXISTING conversation (it keeps its full context),
 *  - a QUICK call (fresh throwaway session in a calls folder — the
 *    transcript is kept as a normal session file),
 *  - or CALL A NEW AGENT in a chosen working directory.
 *
 * On connect the agent receives [CALL_START_PROMPT] so it behaves like a
 * voice assistant (concise, says hello); on hang-up it receives
 * [CALL_END_PROMPT] and answers in chat with a short recap, so nothing
 * said out loud is lost. While live, the mic streams continuously
 * (Google recognizer, Gboard-style restart loop); each final utterance
 * is sent as a prompt and appears as a caption. Every agent reply is
 * auto-narrated through the daemon TTS pipeline — the same prefetch
 * machinery warms the exact reply while the user reads captions, and
 * speaking over the agent barges in (playback stops on first partial).
 *
 * The optional voice-call MODEL (server tts config) keeps latency sane:
 * the session is switched to it for the call and the previous model is
 * restored on hang-up, before the recap is requested.
 */

private const val ECHO_ROW_FLOOR = 1_000_000_000_000L

const val CALL_START_PROMPT =
    "The user has initiated a voice call. Keep all responses concise and " +
    "conversational — a few sentences, no lists, no code, no markdown. " +
    "Start by saying Hello."
const val CALL_END_PROMPT =
    "The user has ended the voice call. Revert to your normal behaviors. " +
    "Send the user a short recap message of your conversation."

@Composable
fun CallScreen(
    serverId: String,
    sessionId: String?,          // null → create a hosted session at [cwd]
    cwd: String?,
    onBack: () -> Unit,
    onOpenChat: (String) -> Unit, // hand off to chat after hang-up (recap lands there)
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val api: PiduxApi? = remember { runCatching { PiduxRepo.apiFor(serverId) }.getOrNull() }
    val ttsCfg = PiduxRepo.tts.collectAsState().value

    var phase by remember { mutableStateOf("connecting") } // connecting|live|ending
    var liveSid by remember { mutableStateOf(sessionId ?: "") }
    var captions by remember { mutableStateOf<List<dev.pidux.api.ChatMessage>>(emptyList()) }
    var seconds by remember { mutableStateOf(0) }
    var muted by remember { mutableStateOf(false) }
    var speaker by remember { mutableStateOf(true) }
    var status by remember { mutableStateOf("connecting…") }
    // model to restore on hang-up + message baseline (only narrate what
    // the CALL says, never pre-existing history)
    var restoreTo by remember { mutableStateOf<Pair<String, String>?>(null) }
    var baselineId by remember { mutableStateOf(0L) }

    // ── continuous dictation (mirrors ChatScreen's long-form loop) ──────
    var listening by remember { mutableStateOf(false) }
    var partial by remember { mutableStateOf<String?>(null) }
    var dictating by remember { mutableStateOf(false) }
    var emptyStreak by remember { mutableStateOf(0) }
    val mainHandler = remember { android.os.Handler(android.os.Looper.getMainLooper()) }
    val recognizer = remember { mutableStateOf<android.speech.SpeechRecognizer?>(null) }
    val recogIntent: () -> android.content.Intent = {
        android.content.Intent(android.speech.RecognizerIntent.ACTION_RECOGNIZE_SPEECH).apply {
            putExtra(android.speech.RecognizerIntent.EXTRA_LANGUAGE_MODEL,
                android.speech.RecognizerIntent.LANGUAGE_MODEL_FREE_FORM)
            putExtra(android.speech.RecognizerIntent.EXTRA_LANGUAGE,
                java.util.Locale.getDefault().toLanguageTag())
            putExtra(android.speech.RecognizerIntent.EXTRA_PARTIAL_RESULTS, true)
            putExtra(android.speech.RecognizerIntent.EXTRA_MAX_RESULTS, 1)
        }
    }
    // Sending an utterance (and the call itself) from inside recognizer
    // callbacks — keep the latest closures in refs the listener reads.
    val sendUtterance = remember { mutableStateOf<(String) -> Unit>({ }) }
    var shouldListen by remember { mutableStateOf(false) } // live && !muted

    fun resume() {
        mainHandler.postDelayed(
            { if (dictating && shouldListen) recognizer.value?.startListening(recogIntent()) }, 250)
    }
    val startMic: () -> Unit = {
        if (android.speech.SpeechRecognizer.isRecognitionAvailable(context)) {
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
                            val transient = e in setOf(
                                android.speech.SpeechRecognizer.ERROR_NO_MATCH,
                                android.speech.SpeechRecognizer.ERROR_SPEECH_TIMEOUT,
                                android.speech.SpeechRecognizer.ERROR_CLIENT,
                                android.speech.SpeechRecognizer.ERROR_SERVER,
                                android.speech.SpeechRecognizer.ERROR_NETWORK,
                                android.speech.SpeechRecognizer.ERROR_RECOGNIZER_BUSY)
                            if (transient && shouldListen && ++emptyStreak < 30) resume()
                            else { dictating = false; listening = false; partial = null }
                        }
                        override fun onPartialResults(b: android.os.Bundle?) {
                            partial = b?.getStringArrayList(
                                android.speech.RecognizerIntent.EXTRA_RESULTS)?.firstOrNull()
                            if (!partial.isNullOrBlank()) {
                                emptyStreak = 0
                                // Barge-in: the user talking over the agent
                                // kills playback instantly (gpt-realtime et al).
                                Tts.stop()
                            }
                        }
                        override fun onResults(b: android.os.Bundle?) {
                            var t = b?.getStringArrayList(
                                android.speech.RecognizerIntent.EXTRA_RESULTS)
                                ?.firstOrNull()?.trim().orEmpty()
                            if (t.isEmpty()) {
                                t = b?.keySet()?.firstOrNull { it.contains("result", true) }
                                    ?.let { k -> b.getStringArrayList(k)?.firstOrNull()?.trim().orEmpty() }
                                    .orEmpty()
                            }
                            if (t.isNotEmpty() && shouldListen) {
                                emptyStreak = 0
                                sendUtterance.value(t)
                            }
                            if (dictating && shouldListen) resume()
                            else { listening = false; partial = null }
                        }
                    })
                    recognizer.value = r
                }
            partial = null
            dictating = true
            emptyStreak = 0
            rec.startListening(recogIntent())
        }
    }
    val stopMic: () -> Unit = {
        dictating = false; listening = false
        mainHandler.removeCallbacksAndMessages(null)
        runCatching { recognizer.value?.stopListening() }
    }
    val micPerm = rememberLauncherForActivityResult(
        ActivityResultContracts.RequestPermission()
    ) { granted -> if (granted) { shouldListen = true; startMic() } }

    // ── connect ───────────────────────────────────────────────────────────
    LaunchedEffect(Unit) {
        if (api == null) { status = "server unreachable"; phase = "ending"; return@LaunchedEffect }
        withContext(Dispatchers.IO) {
            try {
                if (liveSid.isBlank()) {
                    val name = "Call " + java.text.SimpleDateFormat("MM-dd HH:mm", java.util.Locale.US)
                        .format(java.util.Date())
                    val dir = cwd ?: "/root"
                    // A calls folder that no longer exists made the hosted
                    // spawn fail with a misleading fork/exec error.
                    runCatching { api.mkdir(dir) }
                    liveSid = api.createSession(dir, name, null, null).id
                    // Remember who to call: the lock-screen / Assistant
                    // "Voice call" entry point dials this server first.
                    context.applicationContext.getSharedPreferences("pidux", 0)
                        .edit().putString("last_call_server", serverId).apply()
                }
                // Optional faster model for the call; remember the current
                // one so hang-up restores it before the recap prompt.
                val srv = runCatching { api.ttsConfig() }.getOrNull()
                if (!srv?.voiceModel.isNullOrBlank()) {
                    val cur = runCatching { api.sessionModels(liveSid).current }.getOrNull()
                    restoreTo = cur?.let { it.provider to it.id }
                    runCatching {
                        api.setModel(liveSid, srv!!.voiceProvider?.ifBlank { null } ?: "openai",
                            srv.voiceModel!!)
                    }
                }
                runCatching { api.sendPrompt(liveSid, CALL_START_PROMPT) }
                // baseline: never narrate history, only what the call says
                baselineId = runCatching {
                    api.messages(liveSid, 1, 0, 0).maxOfOrNull { it.rowid } ?: 0L
                }.getOrDefault(0L)
                phase = "live"
                shouldListen = true
            } catch (e: Exception) {
                status = "call failed: ${e.message ?: "error"}"
                phase = "ending"
            }
        }
    }

    // mic on/off with mute + phase
    LaunchedEffect(shouldListen, phase) {
        if (phase == "live" && shouldListen && !muted) {
            if (context.checkSelfPermission(android.Manifest.permission.RECORD_AUDIO)
                != android.content.pm.PackageManager.PERMISSION_GRANTED
            ) micPerm.launch(android.Manifest.permission.RECORD_AUDIO)
            else if (!dictating) startMic()
        } else stopMic()
    }
    // call timer
    LaunchedEffect(phase) {
        while (phase == "live") { kotlinx.coroutines.delay(1000); seconds++ }
    }
    // caption + auto-narration poller: assistant messages past the
    // baseline are the agent's voice; play them through the daemon wav.
    LaunchedEffect(phase, liveSid) {
        if (phase != "live" || liveSid.isBlank() || api == null) return@LaunchedEffect
        var seen = baselineId
        // Tool bubbles ("⟨tool:bash⟩" rows) and pure-marker assistant rows
        // are plumbing, not speech — narrating them produced garbage
        // audio on the first real call.
        val toolBubble = Regex("⟨tool:[^⟩]*⟩")
        // The timestamps extension stamps user rows ("[12/10/26 17:17:12]
        // …"). In chat that's a feature; on a call it's clutter, and it
        // silently broke echo-dedup (server copy never equalled the local
        // echo) so every utterance appeared twice.
        val tsPrefix = Regex("\\[\\d{2}/\\d{2}/\\d{2} \\d{2}:\\d{2}:\\d{2}\\] ?")
        // (rowid, text) of the last-narrated and last-seen assistant rows.
        // Speaking only what was ALSO seen unchanged on the previous poll
        // keeps streaming partials ("Eight.") from being narrated while
        // the real answer ("About 35.7.") is still growing.
        var spokenKey: Pair<Long, String>? = null
        var candidate: Pair<Long, String>? = null
        while (phase == "live") {
            // try/catch per iteration: a poller that dies silently costs
            // the user the entire call's audio and leaves no trace.
            try {
                // Overlap window (seen-6, not seen): assistant rows are
                // UPSERTED as pi streams — the rowid appears early with
                // partial text and grows. A strict after=seen poll would
                // caption the partial and never see the final text.
                val from = maxOf(baselineId, seen - 6)
                val msgs = runCatching { api.messages(liveSid, 30, 0, from) }
                    .getOrDefault(emptyList())
                if (msgs.isNotEmpty()) {
                    seen = maxOf(seen, msgs.maxOf { it.rowid })
                    val fresh = msgs.filter {
                        it.rowid > baselineId &&
                        (it.role == "assistant" || it.role == "user") &&
                        it.text.isNotBlank() &&
                        !(it.role == "assistant" &&
                            it.text.replace(toolBubble, " ").isBlank())
                    }.map { it.copy(text = tsPrefix.replace(it.text, "").trim()) } // replace() strips ALL stamps (queue-flushed prompts can carry doubles); trim kills the leading \n\n every assistant row starts with — that was the gap under the agent label
                        .filter { it.text.isNotBlank() }
                    if (fresh.isNotEmpty()) {
                        // Upsert by rowid so a grown row REPLACES its
                        // partial caption; drop server copies of our own
                        // utterances (sendUtterance already echoed them —
                        // compare on stripped text, the old raw compare
                        // never matched through the timestamp prefix).
                        val byId = LinkedHashMap<Long, dev.pidux.api.ChatMessage>()
                        captions.forEach { byId[it.rowid] = it }
                        fresh.forEach { m ->
                            // Local echoes are the only captions with
                            // millis-scale rowids (sendUtterance); a server
                            // copy of one is a dup of such an echo. (The
                            // old c.rowid < m.rowid guard was always false
                            // against millis rowids — the dupe came back.)
                            val dup = m.role == "user" && captions.any { c ->
                                c.role == "user" && c.rowid > ECHO_ROW_FLOOR &&
                                c.text.trim() == m.text
                            }
                            if (!dup) byId[m.rowid] = m
                        }
                        captions = byId.values.sortedBy { it.rowid }.takeLast(120)
                    }
                    // highest rowid wins, never rely on page order
                    val last = fresh.filter { it.role == "assistant" }
                        .maxByOrNull { it.rowid }
                    val lastKey = last?.let { it.rowid to it.text }
                    if (speaker && lastKey != null && lastKey == candidate &&
                        lastKey != spokenKey) {
                        spokenKey = lastKey
                        val spoken = Tts.plain(lastKey.second)
                        if (spoken.isNotBlank()) {
                            val k = Tts.key(spoken, ttsCfg.speed)
                            var f = Tts.cacheGet(context, k, liveSid)
                            if (f == null) f = runCatching { api.ttsSpeak(spoken, ttsCfg.speed) }
                                .getOrNull()?.let { b ->
                                    Tts.store(context, k, liveSid, b)
                                    Tts.cacheGet(context, k, liveSid)
                                }
                            if (f == null) {
                                // Engine blip (the lab Kokoro self-recycles
                                // under memory pressure and refuses for
                                // ~a minute) — one retry, then let the
                                // caption stand as the fallback.
                                kotlinx.coroutines.delay(3000)
                                f = runCatching { api.ttsSpeak(spoken, ttsCfg.speed) }
                                    .getOrNull()?.let { b ->
                                        Tts.store(context, k, liveSid, b)
                                        Tts.cacheGet(context, k, liveSid)
                                    }
                            }
                            android.util.Log.d("pidux-call",
                                "speak rowid=${lastKey.first} ok=${f != null} len=${spoken.length}")
                            if (f != null) Tts.play(k, f)
                        }
                    }
                    candidate = lastKey
                }
            } catch (e: Exception) {
                android.util.Log.e("pidux-call", "poller iteration failed", e)
            }
            kotlinx.coroutines.delay(1100)
        }
    }

    // send one transcribed utterance as a prompt + caption it immediately
    sendUtterance.value = { t ->
        captions = captions + dev.pidux.api.ChatMessage(role = "user", text = t,
            rowid = System.currentTimeMillis())
        partial = null
        scope.launch(Dispatchers.IO) {
            runCatching { api?.sendPrompt(liveSid, t) }
        }
    }

    val hangUp: () -> Unit = {
        if (phase == "live") {
            phase = "ending"
            shouldListen = false
            stopMic()
            Tts.stop()
            scope.launch(Dispatchers.IO) {
                restoreTo?.let { (p, m) -> runCatching { api?.setModel(liveSid, p, m) } }
                runCatching { api?.sendPrompt(liveSid, CALL_END_PROMPT) }
                withContext(Dispatchers.Main) { onOpenChat(liveSid) }
            }
        } else onBack()
    }

    // ── UI ────────────────────────────────────────────────────────────────
    val pulse = rememberInfiniteTransition(label = "callpulse")
    val pscale by pulse.animateFloat(0.94f, 1.06f,
        infiniteRepeatable(tween(900), RepeatMode.Reverse), label = "ps")
    Column(
        Modifier.fillMaxSize().background(MaterialTheme.colorScheme.surface),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Row(
            Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 4.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            IconButton(onClick = { if (phase == "live") hangUp() else onBack() }) {
                Icon(Icons.Default.Close, "close", tint = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            Spacer(Modifier.weight(1f))
            Column(horizontalAlignment = Alignment.CenterHorizontally) {
                Text(if (phase == "live") "in call" else phase,
                    fontSize = 13.sp, fontWeight = FontWeight.SemiBold,
                    color = if (phase == "live") MaterialTheme.colorScheme.primary
                            else MaterialTheme.colorScheme.onSurfaceVariant)
                Text("%02d:%02d".format(seconds / 60, seconds % 60),
                    fontSize = 12.sp, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            Spacer(Modifier.weight(1f))
            Spacer(Modifier.width(48.dp))
        }
        // orb / status
        Box(
            Modifier.fillMaxWidth().padding(top = 18.dp, bottom = 8.dp),
            contentAlignment = Alignment.Center,
        ) {
            Column(horizontalAlignment = Alignment.CenterHorizontally) {
                Box(
                    Modifier.size(92.dp).scale(if (listening) pscale else 1f)
                        .background(
                            if (listening) MaterialTheme.colorScheme.primary.copy(alpha = 0.28f)
                            else MaterialTheme.colorScheme.primary.copy(alpha = 0.12f),
                            CircleShape),
                    contentAlignment = Alignment.Center,
                ) {
                    Text(
                        if (listening) "listening" else if (phase == "live") "…" else status,
                        fontSize = 12.sp, fontWeight = FontWeight.Medium,
                        color = MaterialTheme.colorScheme.primary,
                        textAlign = TextAlign.Center,
                    )
                }
                if (!partial.isNullOrBlank()) {
                    Text("“$partial”", fontSize = 13.sp,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.padding(top = 8.dp))
                }
            }
        }
        // captions
        LazyColumn(
            Modifier.weight(1f).fillMaxWidth().padding(horizontal = 14.dp),
            verticalArrangement = Arrangement.Bottom,
            reverseLayout = true,
        ) {
            // reverseLayout + reversed list = newest pinned at the bottom
            items(captions.asReversed(), key = { "${it.rowid}-${it.role}-${it.text.take(24)}" }) { m ->
                val user = m.role == "user"
                Row(
                    Modifier.fillMaxWidth().padding(vertical = 3.dp),
                    horizontalArrangement = if (user) Arrangement.End else Arrangement.Start,
                ) {
                    Column(
                        Modifier
                            .widthIn(max = 320.dp)
                            .background(
                                if (user) MaterialTheme.colorScheme.primary.copy(alpha = 0.14f)
                                else MaterialTheme.colorScheme.surfaceVariant,
                                RoundedCornerShape(14.dp))
                            .padding(horizontal = 12.dp, vertical = 8.dp),
                    ) {
                        Text(if (user) "you" else "agent",
                            fontSize = 10.sp, fontWeight = FontWeight.SemiBold,
                            color = MaterialTheme.colorScheme.onSurfaceVariant)
                        Text(m.text, fontSize = 14.sp,
                            color = MaterialTheme.colorScheme.onSurface)
                    }
                }
            }
        }
        // controls
        Row(
            Modifier.fillMaxWidth().padding(bottom = 26.dp, top = 10.dp),
            horizontalArrangement = Arrangement.SpaceEvenly,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            IconButton(onClick = {
                muted = !muted
                shouldListen = !muted
                if (muted) { stopMic(); partial = null }
            }) {
                Icon(if (muted) Icons.Default.MicOff else Icons.Default.Mic, "mute",
                    tint = if (muted) MaterialTheme.colorScheme.error
                           else MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.size(30.dp))
            }
            // hang up
            Box(
                Modifier.size(72.dp).background(MaterialTheme.colorScheme.error, CircleShape)
                    .clickable { hangUp() },
                contentAlignment = Alignment.Center,
            ) {
                Icon(Icons.Default.CallEnd, "hang up", tint = Color.White,
                    modifier = Modifier.size(32.dp))
            }
            IconButton(onClick = {
                speaker = !speaker
                if (!speaker) Tts.stop()
            }) {
                Icon(if (speaker) Icons.Default.VolumeUp else Icons.Default.VolumeOff,
                    "speaker", tint = MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.size(30.dp))
            }
        }
    }
}

/** Minimal server-side folder browser (via /api/fs/dirs) used to root a
 *  "call a new agent" session at a working directory. */
@Composable
fun FolderPickerDialog(api: PiduxApi?, onDismiss: () -> Unit, onPick: (String) -> Unit) {
    var path by remember { mutableStateOf("/root") }
    var dirs by remember { mutableStateOf<List<dev.pidux.api.DirEntry>>(emptyList()) }
    var err by remember { mutableStateOf("") }
    LaunchedEffect(path) {
        if (api == null) { err = "server unreachable"; return@LaunchedEffect }
        runCatching { api.listDirs(path) }
            .onSuccess { dirs = it.dirs; err = "" }
            .onFailure { err = it.message ?: "error" }
    }
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = { onPick(path) }) { Text("Call here") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
        title = { Text("Agent working directory") },
        text = {
            Column(Modifier.height(340.dp)) {
                Text(path, fontSize = 12.sp, fontWeight = FontWeight.SemiBold,
                    color = MaterialTheme.colorScheme.primary)
                if (err.isNotEmpty())
                    Text(err, fontSize = 12.sp, color = MaterialTheme.colorScheme.error)
                if (path != "/") {
                    TextButton(
                        onClick = {
                            path = path.trimEnd('/').substringBeforeLast('/').ifBlank { "/" }
                        }) { Text("up to parent", fontSize = 13.sp) }
                }
                LazyColumn(Modifier.weight(1f)) {
                    items(dirs, key = { it.path }) { d ->
                        Row(
                            Modifier.fillMaxWidth().clickable { path = d.path }
                                .padding(vertical = 10.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text("\u25B8", fontSize = 12.sp,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                            Spacer(Modifier.width(8.dp))
                            Text(d.name, fontSize = 14.sp)
                        }
                    }
                }
            }
        },
    )
}
