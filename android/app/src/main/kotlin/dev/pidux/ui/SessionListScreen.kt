package dev.pidux.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.Orientation
import androidx.compose.foundation.gestures.draggable
import androidx.compose.foundation.gestures.rememberDraggableState
import androidx.compose.foundation.layout.offset
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.unit.IntOffset
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Phone
import androidx.compose.material.icons.filled.VisibilityOff
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.*
import androidx.compose.material3.SwipeToDismissBox
import androidx.compose.material3.SwipeToDismissBoxValue
import androidx.compose.material3.rememberSwipeToDismissBoxState
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.ui.composed
import kotlinx.coroutines.launch
import androidx.compose.material3.SwipeToDismissBox
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import kotlinx.coroutines.delay
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.rememberScrollState
import dev.pidux.api.Session
import dev.pidux.repo.PiduxRepo

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SessionListScreen(onOpen: (serverId: String, id: String) -> Unit, onNew: () -> Unit, onSettings: () -> Unit,
                      activeId: String? = null,
                      // Voice calls: (serverId, sessionId?, cwd?) — sessionId
                      // set = call that conversation; sessionId null + cwd =
                      // new hosted session at cwd; both null = pick a folder
                      // first (host handles the picker).
                      onCall: ((serverId: String, sessionId: String?, cwd: String?) -> Unit)? = null) {
    val sessions by PiduxRepo.sessions.collectAsState()
    val archived by PiduxRepo.archivedSessions.collectAsState()
    var showArchived by remember { mutableStateOf(false) }
    val scope = rememberCoroutineScope()
    val ctx = androidx.compose.ui.platform.LocalContext.current
    val selected = remember { mutableStateListOf<String>() }
    val connected by PiduxRepo.connected.collectAsState()
    val previews by PiduxRepo.previews.collectAsState()
    val needsInput by PiduxRepo.needsInput.collectAsState()
    val configs by PiduxRepo.serverConfigs.collectAsState()
    val connStates by PiduxRepo.connStates.collectAsState()
    var serverFilter by remember { mutableStateOf<Set<String>?>(null) } // null = all servers

    // keep the list fresh even if the websocket is down
    LaunchedEffect(Unit) {
        PiduxRepo.ensureConnected()
        while (true) {
            PiduxRepo.refreshAll()
            delay(5000)
        }
    }

    val activeServers = configs.filter { it.usable }
    val multi = activeServers.size > 1
    val allShown = if (showArchived) archived else sessions
    val filter = serverFilter
    val shown = allShown.filter { filter == null || it.serverId in filter }
    val onlineCount = activeServers.count { connStates[it.id] == true }
    val updateInfo by PiduxRepo.updateInfo.collectAsState()
    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Text(if (selected.isNotEmpty()) "${selected.size} selected"
                         else if (showArchived) "Archived" else "pidux")
                },
                actions = {
                    if (selected.isNotEmpty()) {
                        TextButton(onClick = { selected.clear(); selected.addAll(shown.map { it.id }) }) {
                            Text("select all", color = MaterialTheme.colorScheme.primary)
                        }
                        IconButton(onClick = {
                            val ids = selected.toList()
                            val to = !showArchived
                            val owner = allShown.associate { it.id to it.serverId }
                            scope.launch {
                                ids.groupBy { owner[it] ?: "" }.forEach { (sid, group) ->
                                    if (sid.isNotEmpty()) {
                                        runCatching { PiduxRepo.apiFor(sid).bulkArchive(group, to) }
                                        // an archived conversation's TTS footprint is dead weight
                                        if (to) group.forEach { dev.pidux.ui.Tts.clearSession(ctx, it) }
                                    }
                                }
                                selected.clear()
                                PiduxRepo.refreshAll()
                            }
                        }) {
                            Icon(Icons.Filled.VisibilityOff, if (showArchived) "Unarchive" else "Archive",
                                tint = MaterialTheme.colorScheme.primary)
                        }
                        IconButton(onClick = { selected.clear() }) {
                            Icon(Icons.Filled.Close, "Cancel")
                        }
                    } else {
                        if (!connected) {
                            Text("offline", color = MaterialTheme.colorScheme.error,
                                style = MaterialTheme.typography.labelMedium,
                                modifier = Modifier.padding(end = 8.dp))
                        } else if (multi && onlineCount < activeServers.size) {
                            Text("$onlineCount/${activeServers.size} online",
                                color = MaterialTheme.colorScheme.error,
                                style = MaterialTheme.typography.labelMedium,
                                modifier = Modifier.padding(end = 8.dp))
                        }
                        TextButton(onClick = { showArchived = !showArchived }) {
                            Text(if (showArchived) "all" else "archived",
                                color = if (showArchived) MaterialTheme.colorScheme.primary
                                        else MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                        IconButton(onClick = onNew) { Icon(Icons.Filled.Add, "New session") }
                        if (onCall != null) {
                            // Phone-call entry points for agents that are not
                            // in the list yet: a quick throwaway call, or a
                            // fresh agent bound to a working directory.
                            var callMenu by remember { mutableStateOf(false) }
                            Box { 
                                IconButton(onClick = { callMenu = true }) {
                                    Icon(Icons.Filled.Phone, "Voice call",
                                        tint = MaterialTheme.colorScheme.primary)
                                }
                                DropdownMenu(expanded = callMenu,
                                    onDismissRequest = { callMenu = false }) {
                                    DropdownMenuItem(
                                        text = { Text("Quick voice call") },
                                        onClick = {
                                            callMenu = false
                                            val sv = activeServers.firstOrNull { it.usable }?.id
                                                ?: configs.firstOrNull()?.id
                                            if (sv != null) onCall(sv, null, "")
                                        })
                                    DropdownMenuItem(
                                        text = { Text("Call agent in a folder…") },
                                        onClick = {
                                            callMenu = false
                                            val sv = activeServers.firstOrNull { it.usable }?.id
                                                ?: configs.firstOrNull()?.id
                                            if (sv != null) onCall(sv, null, null)
                                        })
                                }
                            }
                        }
                        IconButton(onClick = onSettings) { Icon(Icons.Filled.Settings, "Settings") }
                    }
                }
            )
        }
    ) { pad ->
        val uriHandler = androidx.compose.ui.platform.LocalUriHandler.current
        Column(Modifier.fillMaxSize().padding(pad)) {
        if (multi && selected.isEmpty()) {
            Row(
                Modifier.horizontalScroll(rememberScrollState())
                    .padding(horizontal = 12.dp, vertical = 4.dp),
                horizontalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                FilterChip(
                    selected = serverFilter == null,
                    onClick = { serverFilter = null },
                    label = { Text("all", style = MaterialTheme.typography.labelMedium) },
                )
                activeServers.forEach { c ->
                    val on = serverFilter?.contains(c.id) == true
                    val tint = serverColor(c.id)
                    FilterChip(
                        selected = on,
                        onClick = {
                            serverFilter = if (on) (serverFilter?.minus(c.id))
                                           else (serverFilter ?: emptySet()) + c.id
                            if (serverFilter?.isEmpty() == true) serverFilter = null
                        },
                        colors = FilterChipDefaults.filterChipColors(
                            containerColor = tint.copy(alpha = 0.10f),
                            selectedContainerColor = tint.copy(alpha = 0.28f),
                        ),
                        label = {
                            Row(verticalAlignment = Alignment.CenterVertically) {
                                Surface(
                                    shape = CircleShape,
                                    color = if (connStates[c.id] == true) tint
                                            else MaterialTheme.colorScheme.error,
                                    modifier = Modifier.size(7.dp),
                                ) {}
                                Spacer(Modifier.width(5.dp))
                                Text(c.shortName, style = MaterialTheme.typography.labelMedium)
                            }
                        },
                    )
                }
            }
        }
        updateInfo?.takeIf { it.available }?.let { u ->
            // In-app update: fetch the APK the release already publishes
            // and hand it straight to the package installer — no browser
            // hop. The one OS gate we cannot pass silently is "install
            // unknown apps", so the banner deep-links that single toggle
            // when it is off. "web" remains as the old escape hatch.
            val dl by dev.pidux.update.Updater.state.collectAsState()
            var needPerm by remember(u.url) { mutableStateOf(false) }
            LaunchedEffect(dl, u.url) {
                val d = dl
                if (d is dev.pidux.update.UpdateDownload.Ready) {
                    if (!dev.pidux.update.Updater.canInstall(ctx)) needPerm = true
                    else dev.pidux.update.Updater.install(ctx, d.file)
                }
            }
            Surface(
                color = MaterialTheme.colorScheme.secondaryContainer,
                modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 6.dp)
            ) {
                Row(Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
                    verticalAlignment = Alignment.CenterVertically) {
                    Column(Modifier.weight(1f)) {
                        Text(
                            if (u.channel == "main") "New build ${u.label} on main"
                            else "pidux ${u.label} available",
                            style = MaterialTheme.typography.bodyMedium
                        )
                        val d = dl
                        if (d is dev.pidux.update.UpdateDownload.Failed)
                            Text(d.message, fontSize = 11.sp,
                                color = MaterialTheme.colorScheme.error)
                    }
                    when (val d = dl) {
                        is dev.pidux.update.UpdateDownload.Downloading ->
                            Text("${d.percent}%", style = MaterialTheme.typography.labelLarge,
                                color = MaterialTheme.colorScheme.primary)
                        is dev.pidux.update.UpdateDownload.Ready ->
                            TextButton(onClick = {
                                if (!dev.pidux.update.Updater.install(ctx, d.file))
                                    needPerm = true
                            }) { Text("install") }
                        else ->
                            TextButton(onClick = {
                                scope.launch {
                                    dev.pidux.update.Updater.download(ctx, u.url, u.label)
                                }
                            }) { Text(if (d is dev.pidux.update.UpdateDownload.Failed) "retry" else "update") }
                    }
                    if (needPerm) {
                        TextButton(onClick = {
                            ctx.startActivity(
                                dev.pidux.update.Updater.installPermissionIntent(ctx))
                        }) { Text("allow installs") }
                    }
                    TextButton(onClick = { uriHandler.openUri(u.url.toString()) }) {
                        Text("web", style = MaterialTheme.typography.labelMedium)
                    }
                    TextButton(onClick = {
                        dev.pidux.update.Updater.reset()
                        PiduxRepo.dismissUpdate()
                    }) { Text("x") }
                }
            }
        }
        if (shown.isEmpty()) {
            Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                Column(horizontalAlignment = Alignment.CenterHorizontally) {
                    Text(if (showArchived) "Nothing archived" else if (connected) "No conversations yet" else "Connecting…",
                        style = MaterialTheme.typography.titleMedium)
                    Spacer(Modifier.height(8.dp))
                    Text("Tap + to start a pi session, or open pi on this machine.",
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
            }
        } else {
            LazyColumn(Modifier.fillMaxSize()) {
                items(shown, key = { it.id }) { s ->
                    // Custom swipe instead of SwipeToDismissBox: Material's
                    // confirmValueChange fires when the drag CROSSES the
                    // threshold mid-gesture, so dragging back did not cancel
                    // — the row archived anyway. Here the archive commits
                    // only if the finger is RELEASED beyond 40% of the width.
                    var offX by remember(s.id) { mutableStateOf(0f) }
                    var rowW by remember(s.id) { mutableStateOf(0f) }
                    Box(Modifier.fillMaxWidth().onSizeChanged { rowW = it.width.toFloat() }) {
                        val frac = (kotlin.math.abs(offX) / (rowW * 0.4f).coerceAtLeast(1f)).coerceIn(0f, 1f)
                        if (frac > 0.12f) {
                            Box(
                                Modifier.fillMaxSize().padding(horizontal = 16.dp),
                                contentAlignment = if (offX < 0f) Alignment.CenterEnd else Alignment.CenterStart,
                            ) {
                                Icon(
                                    Icons.Filled.VisibilityOff,
                                    if (s.archived) "Unarchive" else "Archive",
                                    tint = MaterialTheme.colorScheme.primary.copy(alpha = 0.35f + 0.65f * frac),
                                )
                            }
                        }
                        Box(
                            Modifier.fillMaxWidth()
                                .offset { IntOffset(offX.toInt(), 0) }
                                .draggable(
                                    orientation = Orientation.Horizontal,
                                    enabled = selected.isEmpty(),
                                    state = rememberDraggableState { d ->
                                        if (rowW > 0f) offX = (offX + d).coerceIn(-rowW * 0.9f, rowW * 0.9f)
                                    },
                                    onDragStopped = {
                                        if (rowW > 0f && kotlin.math.abs(offX) >= rowW * 0.4f) {
                                            scope.launch {
                                                runCatching { PiduxRepo.apiFor(s.serverId).archive(s.id, !s.archived) }
                                                // wipe cached audio + narration when archiving
                                                if (!s.archived) dev.pidux.ui.Tts.clearSession(ctx, s.id)
                                                PiduxRepo.refreshAll()
                                            }
                                        }
                                        // always ease the row back to rest
                                        val from = offX
                                        scope.launch {
                                            var t = 0f
                                            while (t < 1f) {
                                                kotlinx.coroutines.delay(12)
                                                t += 0.14f
                                                offX = from * (1f - t).coerceAtLeast(0f)
                                            }
                                            offX = 0f
                                        }
                                    },
                                ),
                        ) {
                            ConversationRow(
                                s,
                                previews[s.id] ?: s.cwd,
                                serverLabel = if (multi && s.serverId.isNotBlank())
                                    configs.firstOrNull { it.id == s.serverId }?.shortName else null,
                                serverTint = if (multi && s.serverId.isNotBlank())
                                    serverColor(s.serverId) else null,
                                unread = false,
                                waiting = s.id in needsInput,
                                isSelected = selected.contains(s.id) || s.id == activeId,
                                onClick = {
                                    if (selected.isNotEmpty()) {
                                        if (!selected.remove(s.id)) selected.add(s.id)
                                    } else onOpen(s.serverId, s.id)
                                },
                                onLongClick = { if (selected.isEmpty()) selected.add(s.id) },
                                onCall = onCall?.let { f -> { f(s.serverId, s.id, null) } },
                            )
                        }
                    }
                    HorizontalDivider(color = MaterialTheme.colorScheme.surfaceVariant)
                }
            }
        }
        }
    }
}

@OptIn(ExperimentalFoundationApi::class)
@Composable
fun ConversationRow(s: Session, preview: String, unread: Boolean,
                    isSelected: Boolean = false,
                    serverLabel: String? = null, serverTint: Color? = null,
                    waiting: Boolean = false,
                    onCall: (() -> Unit)? = null,
                    onClick: () -> Unit, onLongClick: () -> Unit = {}) {
    Row(
        Modifier.fillMaxWidth()
            .background(if (isSelected) MaterialTheme.colorScheme.primary.copy(alpha = 0.14f)
                        else MaterialTheme.colorScheme.surface)
            .combinedClickable(onClick = onClick, onLongClick = onLongClick)
            .padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically
    ) {
        val color = when {
            s.live -> MaterialTheme.colorScheme.primary
            s.status == "exited" || s.status == "closed" || s.status == "detached" -> MaterialTheme.colorScheme.outline
            else -> MaterialTheme.colorScheme.secondary
        }
        Box(
            Modifier.size(48.dp).clip(CircleShape).background(color.copy(alpha = 0.18f)),
            contentAlignment = Alignment.Center
        ) {
            Text(
                s.title.take(1).uppercase(),
                style = MaterialTheme.typography.titleLarge,
                color = color,
                fontWeight = FontWeight.Bold
            )
            if (s.live) Box(
                Modifier.align(Alignment.BottomEnd).padding(4.dp).size(12.dp)
                    .clip(CircleShape).background(MaterialTheme.colorScheme.primary)
            )
        }
        Spacer(Modifier.width(14.dp))
        Column(Modifier.weight(1f)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(
                    s.title,
                    style = MaterialTheme.typography.titleMedium,
                    maxLines = 1, overflow = TextOverflow.Ellipsis,
                    fontWeight = if (unread) FontWeight.Bold else FontWeight.Normal,
                    modifier = Modifier.weight(1f, false)
                )
                Spacer(Modifier.width(8.dp))
                Text(
                    relativeTime(s.lastActiveAt),
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant
                )
                if (serverLabel != null && serverTint != null) {
                    Spacer(Modifier.width(8.dp))
                    ServerPill(serverLabel, serverTint)
                }
                if (waiting) {
                    Spacer(Modifier.width(8.dp))
                    ServerPill("waiting", Color(0xFFE8A317))
                }
            }
            Text(
                preview.ifBlank { s.cwd },
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1, overflow = TextOverflow.Ellipsis
            )
            Text(
                buildString {
                    append(s.mode)
                    s.model?.let { append(" · "); append(it) }
                    append(" · ${s.messageCount} msgs")
                },
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.outline
            )
        }
        if (onCall != null) {
            // Tap-to-call this conversation — the agent keeps its full
            // context; the call prompt makes it speak like a phone agent.
            IconButton(
                onClick = onCall,
                modifier = Modifier.padding(start = 2.dp).size(40.dp),
            ) {
                Icon(Icons.Filled.Phone, "Voice call",
                    tint = MaterialTheme.colorScheme.primary,
                    modifier = Modifier.size(20.dp))
            }
        }
    }
}

fun relativeTime(iso: String): String {
    return try {
        val t = java.time.Instant.parse(iso)
        val secs = java.time.Duration.between(t, java.time.Instant.now()).seconds
        when {
            secs < 60 -> "now"
            secs < 3600 -> "${secs / 60}m"
            secs < 86400 -> "${secs / 3600}h"
            secs < 604800 -> "${secs / 86400}d"
            else -> t.atZone(java.time.ZoneId.systemDefault())
                .format(java.time.format.DateTimeFormatter.ofPattern("MMM d"))
        }
    } catch (_: Exception) {
        ""
    }
}

/**
 * Deterministic identity color for a server: the same host always looks the
 * same across the list pills, filter chips and the chat top bar, so muscle
 * memory ("teal = lab, orange = vault") replaces reading labels.
 */
fun serverColor(id: String): Color {
    val hue = ((id.hashCode() and 0x7fffffff) % 360).toFloat()
    return Color.hsv(hue, 0.55f, 0.80f)
}

/** Small tinted chip naming the upstream host (dot + label). */
@Composable
fun ServerPill(label: String, color: Color, modifier: Modifier = Modifier) {
    Surface(color = color.copy(alpha = 0.16f), shape = RoundedCornerShape(6.dp),
        modifier = modifier) {
        Row(Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
            verticalAlignment = Alignment.CenterVertically) {
            Box(Modifier.size(6.dp).clip(CircleShape).background(color))
            Spacer(Modifier.width(4.dp))
            Text(
                label,
                style = MaterialTheme.typography.labelSmall,
                color = color,
                fontWeight = FontWeight.Medium,
                maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
        }
    }
}
