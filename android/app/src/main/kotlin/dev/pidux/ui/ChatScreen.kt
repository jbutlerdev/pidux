package dev.pidux.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.ui.focus.onFocusEvent
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Stop
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.pidux.api.ChatMessage
import dev.pidux.api.Session
import dev.pidux.repo.PiduxRepo
import kotlinx.coroutines.launch
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ChatScreen(sessionId: String, onBack: () -> Unit) {
    val api = PiduxRepo.api
    val scope = rememberCoroutineScope()

    var session by remember { mutableStateOf<Session?>(null) }
    val messages = remember { mutableStateListOf<ChatMessage>() }
    val seen = remember { mutableSetOf<String>() }
    var streaming by remember { mutableStateOf<String?>(null) }
    var input by remember { mutableStateOf("") }
    var loadingOlder by remember { mutableStateOf(false) }
    var sending by remember { mutableStateOf(false) }
    var oldestRowid by remember { mutableStateOf(0L) }
    var noMoreOlder by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }
    var menuOpen by remember { mutableStateOf(false) }

    val listState = rememberLazyListState()

    suspend fun loadInitial() {
        try {
            session = api.session(sessionId)
            val page = api.messages(sessionId, limit = 100)
            messages.clear(); seen.clear()
            for (m in page) if (seen.add(m.entryId)) messages.add(m)
            oldestRowid = page.firstOrNull()?.rowid ?: 0
            noMoreOlder = page.size < 100
        } catch (e: Exception) {
            error = e.message
        }
    }

    LaunchedEffect(sessionId) { loadInitial() }

    // realtime events for this session
    LaunchedEffect(sessionId) {
        PiduxRepo.events.collect { ev ->
            if (ev.sessionId != sessionId) return@collect
            when (ev.type) {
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
                                rowid = System.currentTimeMillis(),
                            )
                        )
                        if (role == "assistant") streaming = null
                    }
                }
                "delta" -> {
                    val t = (ev.data as? kotlinx.serialization.json.JsonObject)
                        ?.get("text")?.jsonPrimitive?.contentOrNull ?: ""
                    streaming = (streaming ?: "") + t
                }
                "status" -> {
                    val st = (ev.data as? kotlinx.serialization.json.JsonObject)
                        ?.get("status")?.jsonPrimitive?.contentOrNull
                    session = session?.copy(status = st ?: session!!.status)
                }
                "agent_settled" -> streaming = null
                "session" -> {
                    (ev.data as? kotlinx.serialization.json.JsonObject)?.let {
                        session = api.json.decodeFromJsonElement(Session.serializer(), it)
                    }
                }
            }
        }
    }

    // load older messages when scrolled to the bottom (reverseLayout: bottom = end)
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
                    var added = 0
                    for (m in page) if (seen.add(m.entryId)) { messages.add(m); added++ }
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
                        Text(
                            listOfNotNull(
                                session?.status,
                                session?.model,
                                session?.cwd?.substringAfterLast('/')?.ifBlank { session!!.cwd }
                            ).joinToString(" · "),
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1, overflow = TextOverflow.Ellipsis
                        )
                    }
                },
                actions = {
                    if (live) {
                        IconButton(onClick = { scope.launch { runCatching { api.abort(sessionId) } } }) {
                            Icon(Icons.Filled.Stop, "Abort", tint = MaterialTheme.colorScheme.error)
                        }
                    }
                    Box {
                        IconButton(onClick = { menuOpen = true }) { Icon(Icons.Filled.Close, "More") }
                        DropdownMenu(menuOpen, { menuOpen = false }) {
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
            LazyColumn(
                state = listState,
                reverseLayout = true,
                modifier = Modifier.weight(1f).fillMaxWidth()
                    .background(MaterialTheme.colorScheme.surface),
                contentPadding = PaddingValues(12.dp),
                verticalArrangement = Arrangement.Top,
            ) {
                if (loadingOlder) item { CenterHint("Loading older…") }
                if (noMoreOlder && messages.isNotEmpty()) item { CenterHint("Beginning of session") }
                streaming?.let { s ->
                    item(key = "stream") { Bubble("assistant", s, streaming = true) }
                }
                items(messages.asReversed(), key = { it.entryId }) { m ->
                    when (m.role) {
                        "toolResult" -> ToolBubble(m)
                        "custom", "model_change", "thinking_level_change" ->
                            CenterHint(m.text.ifBlank { m.role })
                        else -> Bubble(m.role, m.text)
                    }
                }
                if (messages.isEmpty() && streaming == null) item {
                    CenterHint(if (error != null) "Error: $error" else "No messages yet — send one below")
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
                        if (state.hasFocus) {
                            val info = listState.layoutInfo
                            val nearBottom = info.totalItemsCount <= 10 ||
                                info.visibleItemsInfo.any { it.index >= info.totalItemsCount - 10 }
                            if (nearBottom) scope.launch { listState.animateScrollToItem(0) }
                        }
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
}

@Composable
private fun CenterHint(text: String) {
    Box(Modifier.fillMaxWidth().padding(vertical = 8.dp), contentAlignment = Alignment.Center) {
        Text(
            text, style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.outline,
            fontStyle = if (text.startsWith("⟨")) FontStyle.Normal else FontStyle.Italic
        )
    }
}

@Composable
private fun Bubble(role: String, text: String, streaming: Boolean = false) {
    if (text.isBlank() && !streaming) return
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
            modifier = Modifier.widthIn(max = 320.dp),
        ) {
            Column(Modifier.padding(12.dp)) {
                if (!user) {
                    Text(
                        role,
                        style = MaterialTheme.typography.labelSmall,
                        fontWeight = FontWeight.SemiBold,
                        color = MaterialTheme.colorScheme.primary
                    )
                    Spacer(Modifier.height(2.dp))
                }
                Text(text.ifBlank { "…" }, style = MaterialTheme.typography.bodyMedium)
                if (streaming) {
                    Spacer(Modifier.height(4.dp))
                    Text("▍", color = MaterialTheme.colorScheme.primary)
                }
            }
        }
    }
}

@Composable
private fun ToolBubble(m: ChatMessage) {
    var expanded by remember(m.entryId) { mutableStateOf(false) }
    val name = toolNameOf(m.entry).ifBlank { "tool" }
    Row(
        Modifier.fillMaxWidth().padding(vertical = 2.dp),
        horizontalArrangement = Arrangement.Start
    ) {
        Surface(
            color = Color(0x11888888),
            shape = RoundedCornerShape(12.dp),
            modifier = Modifier
                .widthIn(max = 340.dp)
                .clickable { expanded = !expanded },
        ) {
            Column(Modifier.padding(horizontal = 12.dp, vertical = 6.dp)) {
                Text(
                    "⚙ $name${if (expanded) " ▾" else " ▸"}",
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.outline
                )
                if (expanded) {
                    Text(
                        m.text.take(4000),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant
                    )
                }
            }
        }
    }
}
