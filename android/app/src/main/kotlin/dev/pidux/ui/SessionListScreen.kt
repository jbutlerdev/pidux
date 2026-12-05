package dev.pidux.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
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
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import kotlinx.coroutines.delay
import dev.pidux.api.Session
import dev.pidux.repo.PiduxRepo

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SessionListScreen(onOpen: (String) -> Unit, onNew: () -> Unit, onSettings: () -> Unit) {
    val sessions by PiduxRepo.sessions.collectAsState()
    val archived by PiduxRepo.archivedSessions.collectAsState()
    var showArchived by remember { mutableStateOf(false) }
    val scope = rememberCoroutineScope()
    val selected = remember { mutableStateListOf<String>() }
    val connected by PiduxRepo.connected.collectAsState()
    val previews by PiduxRepo.previews.collectAsState()

    // keep the list fresh even if the websocket is down
    LaunchedEffect(Unit) {
        PiduxRepo.ensureConnected()
        while (true) {
            PiduxRepo.refreshSessions()
            delay(5000)
        }
    }

    val shown = if (showArchived) archived else sessions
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
                            scope.launch {
                                runCatching { PiduxRepo.api.bulkArchive(ids, to) }
                                selected.clear()
                                PiduxRepo.refreshSessions()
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
                        }
                        TextButton(onClick = { showArchived = !showArchived }) {
                            Text(if (showArchived) "all" else "archived",
                                color = if (showArchived) MaterialTheme.colorScheme.primary
                                        else MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                        IconButton(onClick = onNew) { Icon(Icons.Filled.Add, "New session") }
                        IconButton(onClick = onSettings) { Icon(Icons.Filled.Settings, "Settings") }
                    }
                }
            )
        }
    ) { pad ->
        val uriHandler = androidx.compose.ui.platform.LocalUriHandler.current
        Column(Modifier.fillMaxSize().padding(pad)) {
        updateInfo?.takeIf { it.available }?.let { u ->
            Surface(
                color = MaterialTheme.colorScheme.secondaryContainer,
                modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 6.dp)
            ) {
                Row(Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
                    verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        if (u.channel == "main") "New build ${u.label} on main"
                        else "pidux ${u.label} available",
                        style = MaterialTheme.typography.bodyMedium,
                        modifier = Modifier.weight(1f)
                    )
                    TextButton(onClick = {
                        uriHandler.openUri(u.url.toString())
                    }) { Text("view") }
                    TextButton(onClick = { PiduxRepo.dismissUpdate() }) { Text("x") }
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
                    val dismissState = rememberSwipeToDismissBoxState(
                        confirmValueChange = { v ->
                            if (v != SwipeToDismissBoxValue.Settled) {
                                scope.launch {
                                    runCatching { PiduxRepo.api.archive(s.id, !s.archived) }
                                    PiduxRepo.refreshSessions()
                                }
                            }
                            false // always snap back; the list itself updates
                        }
                    )
                    SwipeToDismissBox(
                        state = dismissState,
                        enableDismissFromStartToEnd = true,
                        enableDismissFromEndToStart = true,
                        backgroundContent = {
                            Box(
                                Modifier.fillMaxSize().padding(horizontal = 20.dp),
                                contentAlignment = if (dismissState.targetValue == SwipeToDismissBoxValue.EndToStart)
                                    Alignment.CenterEnd else Alignment.CenterStart
                            ) {
                                Icon(
                                    Icons.Filled.VisibilityOff,
                                    if (s.archived) "Unarchive" else "Archive",
                                    tint = MaterialTheme.colorScheme.primary
                                )
                            }
                        },
                    ) {
                        Box {
                            ConversationRow(
                                s,
                                previews[s.id] ?: s.cwd,
                                unread = false,
                                isSelected = selected.contains(s.id),
                                onClick = {
                                    if (selected.isNotEmpty()) {
                                        if (!selected.remove(s.id)) selected.add(s.id)
                                    } else onOpen(s.id)
                                },
                                onLongClick = { if (selected.isEmpty()) selected.add(s.id) },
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
