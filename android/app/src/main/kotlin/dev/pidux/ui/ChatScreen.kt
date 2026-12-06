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
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.AutoAwesome
import androidx.compose.material.icons.filled.Build
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.VisibilityOff
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.Stop
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.focus.onFocusEvent
import androidx.compose.ui.platform.LocalLifecycleOwner
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pidux.api.ChatMessage
import dev.pidux.api.Session
import dev.pidux.repo.PiduxRepo
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.datastore.preferences.core.edit
import dev.pidux.dataStore
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonPrimitive

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ChatScreen(serverId: String, sessionId: String, onBack: () -> Unit) {
    val api = PiduxRepo.apiFor(serverId)
    val scope = rememberCoroutineScope()

    var session by remember { mutableStateOf<Session?>(null) }
    val messages = remember { mutableStateListOf<ChatMessage>() }
    val seen = remember { mutableSetOf<String>() }
    var streaming by remember { mutableStateOf<String?>(null) }
    var input by remember { mutableStateOf("") }
    var sending by remember { mutableStateOf(false) }
    var loadingOlder by remember { mutableStateOf(false) }
    var oldestRowid by remember { mutableStateOf(0L) }
    var lastRowid by remember { mutableStateOf(0L) }
    var noMoreOlder by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }
    var menuOpen by remember { mutableStateOf(false) }
    var renameOpen by remember { mutableStateOf(false) }
    var renameText by remember { mutableStateOf("") }
    var generating by remember { mutableStateOf(false) }
    var renderMd by remember(sessionId) { mutableStateOf(PiduxRepo.mdRender.value) }
    val context = androidx.compose.ui.platform.LocalContext.current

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
        } catch (e: Exception) {
            error = e.message
        }
    }

    LaunchedEffect(sessionId) { loadInitial() }

    // periodic resync: guarantees convergence even if a websocket event is lost
    LaunchedEffect(sessionId) {
        while (true) {
            delay(3500)
            try {
                val s = api.session(sessionId)
                session = s
                if (s.status != "running" && streaming != null) streaming = null
                val page = api.messages(sessionId, limit = 50, after = lastRowid)
                for (m in page) if (seen.add(m.entryId)) messages.add(m)
                if (page.isNotEmpty()) lastRowid = maxOf(lastRowid, page.maxOf { it.rowid })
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

    // realtime events for this session
    LaunchedEffect(sessionId) {
        PiduxRepo.events.collect { ev ->
            if (ev.serverId != serverId || ev.sessionId != sessionId) return@collect
            // A malformed/unexpected event payload must never kill the screen/app.
            try { when (ev.type) {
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
                }
                "agent_settled" -> streaming = null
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
                            if (live) WorkingDots(color = MaterialTheme.colorScheme.primary)
                            Text(
                                listOfNotNull(
                                    if (live) "working…" else session?.status,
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
                    if (live) {
                        IconButton(onClick = { scope.launch { runCatching { api.abort(sessionId) } } }) {
                            Icon(Icons.Filled.Stop, "Abort", tint = MaterialTheme.colorScheme.error)
                        }
                    }
                    Box {
                        IconButton(onClick = { menuOpen = true }) { Icon(Icons.Filled.MoreVert, "More") }
                        DropdownMenu(menuOpen, { menuOpen = false }) {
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
            Box(Modifier.weight(1f).fillMaxWidth()) {
            LazyColumn(
                state = listState,
                reverseLayout = true,
                modifier = Modifier.fillMaxSize()
                    .background(MaterialTheme.colorScheme.surface),
                contentPadding = PaddingValues(12.dp),
            ) {
                // declared first = rendered lowest (bottom) in reverseLayout
                if (live && streaming == null) item(key = "working") { WorkingBubble() }
                streaming?.let { s ->
                    item(key = "stream") { Bubble(role = "assistant", text = s, streaming = true) }
                }
                items(messages.asReversed(), key = { it.entryId }) { m ->
                    when (m.role) {
                        "toolResult" -> ToolBubble(m)
                        "custom", "model_change", "thinking_level_change" ->
                            CenterHint(m.text.ifBlank { m.role })
                        else -> Bubble(role = m.role, text = m.text, entry = m.entry,
                                       time = fmtClock(m.ts),
                                       markdown = renderMd && m.role == "assistant")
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
            Row(
                Modifier.fillMaxWidth().padding(8.dp),
                verticalAlignment = Alignment.Bottom
            ) {
                OutlinedTextField(
                    value = input,
                    onValueChange = { input = it },
                    modifier = Modifier.weight(1f).onFocusEvent { state ->
                        if (state.hasFocus && nearBottom) scope.launch { listState.animateScrollToItem(0) }
                    },
                    placeholder = {
                        Text(if (live) "Steer the agent…" else "Message…", maxLines = 1)
                    },
                    maxLines = 6,
                    shape = RoundedCornerShape(24.dp),
                )
                Spacer(Modifier.width(8.dp))
                FilledIconButton(
                    enabled = !sending,
                    onClick = {
                        val text = input.trim()
                        if (text.isEmpty() || sending) return@FilledIconButton
                        input = ""
                        sending = true
                        pendingWhileScrolled = 0
                        scope.launch { listState.animateScrollToItem(0) }
                        scope.launch {
                            try {
                                api.sendPrompt(sessionId, text, if (live) "steer" else null)
                            } catch (e: Exception) {
                                error = e.message
                            }
                            sending = false
                        }
                    },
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

/** Assistant/user bubble. Tool calls (if any) render as chips inside the assistant bubble. */
@Composable
private fun Bubble(role: String, text: String, streaming: Boolean = false,
                   time: String = "",
                   markdown: Boolean = false,
                   entry: kotlinx.serialization.json.JsonElement? = null) {
    val shown = text.trim()
    val calls = if (role == "assistant" && !streaming) toolCallsOf(entry) else emptyList()
    if (shown.isBlank() && !streaming && calls.isEmpty()) return
    val user = role == "user"
    Row(
        Modifier.fillMaxWidth().padding(vertical = 3.dp),
        horizontalArrangement = if (user) Arrangement.End else Arrangement.Start
    ) {
        Surface(
            color = if (user) MaterialTheme.colorScheme.primary
            else MaterialTheme.colorScheme.surfaceVariant,
            contentColor = if (user) MaterialTheme.colorScheme.onPrimary
            else MaterialTheme.colorScheme.onSurfaceVariant,
            shape = RoundedCornerShape(
                topStart = 18.dp, topEnd = 18.dp,
                bottomStart = if (user) 18.dp else 4.dp,
                bottomEnd = if (user) 4.dp else 18.dp,
            ),
            modifier = Modifier.widthIn(max = 340.dp),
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
                        MarkdownText(
                            shown,
                            color = if (user) MaterialTheme.colorScheme.onPrimary
                                    else MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(vertical = 2.dp),
                        )
                    } else {
                        SelectableText(
                            shown,
                            color = if (user) MaterialTheme.colorScheme.onPrimary
                                    else MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
                calls.forEach { ToolCallChip(it) }
                if (streaming) {
                    Text("▍", color = MaterialTheme.colorScheme.primary)
                }
                if (time.isNotBlank()) {
                    Text(
                        time,
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.65f),
                        modifier = Modifier.align(Alignment.End).padding(top = 2.dp),
                    )
                }
            }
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
private fun ToolBubble(m: ChatMessage) {
    var expanded by remember(m.entryId) { mutableStateOf(false) }
    val name = toolNameOf(m.entry).ifBlank { "tool" }
    val failed = isErrorOf(m.entry)
    val preview = m.text.trim().lineSequence().firstOrNull()?.take(80) ?: ""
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

/** "Agent is working" bubble with animated dots. */
@Composable
private fun WorkingBubble() {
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
                    "working…",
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
