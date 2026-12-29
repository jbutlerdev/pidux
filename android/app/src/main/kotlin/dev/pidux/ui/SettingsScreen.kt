package dev.pidux.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.unit.dp
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.datastore.preferences.core.edit
import dev.pidux.BuildConfig
import dev.pidux.KEY_CHANNEL
import dev.pidux.KEY_DAEMON_CHANNEL
import dev.pidux.KEY_MD
import dev.pidux.KEY_NOTIF_DONE
import dev.pidux.KEY_QA_CALL
import dev.pidux.KEY_QA_PROMPT
import dev.pidux.KEY_NOTIF_INPUT
import dev.pidux.KEY_NOTIF_ERROR
import dev.pidux.KEY_URG_DONE
import dev.pidux.KEY_URG_INPUT
import dev.pidux.KEY_URG_ERROR
import dev.pidux.KEY_COL_USER_BUBBLE
import dev.pidux.KEY_COL_USER_LINK
import dev.pidux.KEY_COL_ASST_BUBBLE
import dev.pidux.KEY_COL_ASST_LINK
import dev.pidux.KEY_COL_CHAT_BG
import dev.pidux.KEY_TTS_ENABLED
import dev.pidux.KEY_TTS_URL
import dev.pidux.KEY_TTS_TOKEN
import dev.pidux.KEY_TTS_VOICE
import dev.pidux.KEY_TTS_SPEED
import dev.pidux.KEY_TTS_REWRITE
import dev.pidux.KEY_TTS_CACHE_N
import dev.pidux.KEY_TTS_REWRITE_PROMPT
import dev.pidux.KEY_TTS_PREFETCH
import dev.pidux.dataStore
import dev.pidux.api.DaemonUpdateStatus
import dev.pidux.api.PiduxApi
import dev.pidux.repo.PiduxRepo
import dev.pidux.repo.ServerConfig
import dev.pidux.repo.newServerConfig
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SettingsScreen(
    onSave: (servers: List<ServerConfig>) -> Unit,
    onBack: (() -> Unit)? = null,
    onDisplay: (() -> Unit)? = null,
    onVoice: (() -> Unit)? = null,
    onSubagents: (() -> Unit)? = null,
) {
    val scope = rememberCoroutineScope()
    val context = LocalContext.current

    val configs by PiduxRepo.serverConfigs.collectAsState()
    val connStates by PiduxRepo.connStates.collectAsState()

    // onboarding (no back button) edits a single fresh server inline
    var obServer by remember { mutableStateOf("") }
    var obToken by remember { mutableStateOf("") }
    var obCfId by remember { mutableStateOf("") }
    var obCfSecret by remember { mutableStateOf("") }
    var obStatus by remember { mutableStateOf<String?>(null) }
    var obTesting by remember { mutableStateOf(false) }

    // management: dialog editing a server (null = closed)
    var editing by remember { mutableStateOf<ServerConfig?>(null) }
    var isNew by remember { mutableStateOf(false) }

    // per-server daemon self-update state (key present = fetched;
    // null value = the status call failed)
    val updStates = remember { mutableStateMapOf<String, DaemonUpdateStatus?>() }
    var updateFor by remember { mutableStateOf<ServerConfig?>(null) }
    LaunchedEffect(configs, PiduxRepo.daemonChannel) {
        configs.filter { it.usable }.forEach { cfg ->
            scope.launch {
                updStates[cfg.id] = runCatching {
                    PiduxRepo.apiFor(cfg.id).updateStatus(channel = PiduxRepo.daemonChannel)
                }.getOrNull()
            }
        }
    }

    Scaffold(
        topBar = {
            if (onBack != null) {
                TopAppBar(title = { Text("Settings") }, navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back")
                    }
                })
            }
        }
    ) { pad ->
        Column(
            Modifier.fillMaxSize().padding(pad).padding(24.dp).imePadding()
                .verticalScroll(rememberScrollState()),
            verticalArrangement = Arrangement.spacedBy(16.dp)
        ) {
            if (onBack == null) {
                // ---------------- first-run connect ----------------
                Text("Connect to pidux", style = MaterialTheme.typography.headlineSmall)
                Text(
                    "Add your first pidux daemon. Access token: `piduxd token` or " +
                        "~/.config/pidux/config.json.",
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant
                )
                OutlinedTextField(
                    value = obServer, onValueChange = { obServer = it },
                    label = { Text("Server (host:port or http://…)") },
                    singleLine = true, modifier = Modifier.fillMaxWidth()
                )
                OutlinedTextField(
                    value = obToken, onValueChange = { obToken = it },
                    label = { Text("Token") },
                    singleLine = true, modifier = Modifier.fillMaxWidth()
                )
                OutlinedTextField(
                    value = obCfId, onValueChange = { obCfId = it },
                    label = { Text("Cloudflare Access Client ID (optional)") },
                    singleLine = true, modifier = Modifier.fillMaxWidth()
                )
                OutlinedTextField(
                    value = obCfSecret, onValueChange = { obCfSecret = it },
                    label = { Text("Cloudflare Access Client Secret (optional)") },
                    singleLine = true, visualTransformation = PasswordVisualTransformation(),
                    modifier = Modifier.fillMaxWidth()
                )
                obStatus?.let {
                    Text(it, color = MaterialTheme.colorScheme.primary,
                        style = MaterialTheme.typography.labelMedium)
                }
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                    OutlinedButton(onClick = {
                        obTesting = true; obStatus = "testing…"
                        scope.launch {
                            obStatus = if (PiduxApi(obServer.trim(), obToken.trim(), obCfId.trim(), obCfSecret.trim()).health())
                                "connected ✓" else "unreachable ✗"
                            obTesting = false
                        }
                    }, enabled = !obTesting) { Text("Test") }
                    Button(onClick = {
                        val cfg = newServerConfig(obServer.trim(), obToken.trim(),
                            cfClientId = obCfId.trim(), cfClientSecret = obCfSecret.trim())
                        onSave(listOf(cfg))
                    }) { Text("Save") }
                }
            } else {
                // ---------------- server manager ----------------
                Text("Servers", style = MaterialTheme.typography.titleMedium)
                if (configs.isEmpty()) {
                    Text("No servers yet — add one.",
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
                configs.forEach { cfg ->
                    ListItem(
                        headlineContent = {
                            Row(verticalAlignment = Alignment.CenterVertically) {
                                val online = connStates[cfg.id] == true
                                val dot = when {
                                    !cfg.enabled -> MaterialTheme.colorScheme.outlineVariant
                                    online -> MaterialTheme.colorScheme.primary
                                    else -> MaterialTheme.colorScheme.error
                                }
                                Surface(
                                    shape = androidx.compose.foundation.shape.CircleShape,
                                    color = dot,
                                    modifier = Modifier.size(9.dp),
                                ) {}
                                Spacer(Modifier.width(8.dp))
                                Text(cfg.shortName, style = MaterialTheme.typography.bodyLarge)
                                // daemon version badge: "v1.5.2" quiet, or
                                // "v1.5.2 ↑" tappable when an update is out
                                if (cfg.enabled) when (val st = updStates[cfg.id]) {
                                    null -> if (updStates.containsKey(cfg.id)) {
                                        VersionBadge("?", primary = false, onClick = null)
                                    }
                                    else -> VersionBadge(
                                        if (st.available) "${st.current} ↑" else st.current,
                                        primary = st.available,
                                        onClick = if (st.available) ({ updateFor = cfg }) else null,
                                    )
                                }
                            }
                        },
                        supportingContent = {
                            Text(cfg.baseUrl, style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                        },
                        trailingContent = {
                            Row(verticalAlignment = Alignment.CenterVertically) {
                                IconButton(onClick = { editing = cfg; isNew = false }) {
                                    Icon(Icons.Filled.Edit, "Edit")
                                }
                                Switch(
                                    checked = cfg.enabled,
                                    onCheckedChange = { on ->
                                        onSave(configs.map {
                                            if (it.id == cfg.id) it.copy(enabled = on) else it
                                        })
                                    }
                                )
                            }
                        },
                        modifier = Modifier.clickable { editing = cfg; isNew = false },
                    )
                    HorizontalDivider()
                }
                OutlinedButton(
                    onClick = { editing = newServerConfig("", "", existing = configs); isNew = true },
                    modifier = Modifier.fillMaxWidth(),
                ) {
                    Icon(Icons.Filled.Add, null)
                    Spacer(Modifier.width(6.dp))
                    Text("Add server")
                }
            }

            Spacer(Modifier.height(8.dp))
            HorizontalDivider()
            Spacer(Modifier.height(8.dp))

            // ---------------- quick access ----------------
            // The lock-screen notification actions, launcher long-press
            // shortcuts and Assistant entry points all route through these
            // two targets (MainActivity consumes them).
            Text("Quick access", style = MaterialTheme.typography.titleMedium)
            Text(
                "Where “New prompt” and “Voice call” land from the lock screen, " +
                    "launcher shortcuts and Assistant.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant
            )
            Spacer(Modifier.height(6.dp))
            var qaMenu by remember { mutableStateOf<String?>(null) }
            val qaSessions = PiduxRepo.sessions.value
            fun sessName(sid: String) = qaSessions.firstOrNull { it.id == sid }
                ?.let { "${it.name ?: it.id.take(8)} · ${configs.firstOrNull { c -> c.id == it.serverId }?.shortName ?: "?"}" }
                ?: sid.take(12)
            fun promptLabel(v: String) = when {
                v == "new" -> "New session"
                v.contains("::") -> sessName(v.substringAfterLast("::"))
                else -> "Most recent chat"
            }
            fun callLabel(v: String) = when {
                v.contains("::") -> "Call into · " + sessName(v.substringAfterLast("::"))
                v == "auto" || v.isBlank() -> "Last used server"
                else -> "Quick call · " + (configs.firstOrNull { c -> c.id == v }?.shortName ?: v)
            }
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedButton(onClick = { qaMenu = "prompt" }, modifier = Modifier.weight(1f)) {
                    Text("New prompt → ${promptLabel(PiduxRepo.qaPrompt)}",
                        maxLines = 1, overflow = androidx.compose.ui.text.style.TextOverflow.Ellipsis)
                }
                OutlinedButton(onClick = { qaMenu = "call" }, modifier = Modifier.weight(1f)) {
                    Text("Voice call → ${callLabel(PiduxRepo.qaCall)}",
                        maxLines = 1, overflow = androidx.compose.ui.text.style.TextOverflow.Ellipsis)
                }
            }
            androidx.compose.material3.DropdownMenu(
                expanded = qaMenu != null, onDismissRequest = { qaMenu = null }) {
                val isPrompt = qaMenu == "prompt"
                if (isPrompt) {
                    androidx.compose.material3.DropdownMenuItem(
                        text = { Text("New session (no existing chat)") },
                        onClick = {
                            PiduxRepo.qaPrompt = "new"
                            scope.launch { context.dataStore.edit { it[KEY_QA_PROMPT] = "new" } }
                            qaMenu = null
                        })
                    androidx.compose.material3.DropdownMenuItem(
                        text = { Text("Most recent chat") },
                        onClick = {
                            PiduxRepo.qaPrompt = "recent"
                            scope.launch { context.dataStore.edit { it[KEY_QA_PROMPT] = "recent" } }
                            qaMenu = null
                        })
                } else {
                    androidx.compose.material3.DropdownMenuItem(
                        text = { Text("Last used server (auto)") },
                        onClick = {
                            PiduxRepo.qaCall = "auto"
                            scope.launch { context.dataStore.edit { it[KEY_QA_CALL] = "auto" } }
                            qaMenu = null
                        })
                    configs.filter { it.enabled }.forEach { c ->
                        androidx.compose.material3.DropdownMenuItem(
                            text = { Text("Quick call · ${c.shortName}") },
                            onClick = {
                                PiduxRepo.qaCall = c.id
                                scope.launch { context.dataStore.edit { it[KEY_QA_CALL] = c.id } }
                                qaMenu = null
                            })
                    }
                }
                HorizontalDivider()
                qaSessions.forEach { s ->
                    val short = configs.firstOrNull { c -> c.id == s.serverId }?.shortName ?: "?"
                    androidx.compose.material3.DropdownMenuItem(
                        text = { Text("${s.name ?: s.id.take(8)} · $short") },
                        onClick = {
                            val v = "${s.serverId}::${s.id}"
                            if (isPrompt) {
                                PiduxRepo.qaPrompt = v
                                scope.launch { context.dataStore.edit { it[KEY_QA_PROMPT] = v } }
                            } else {
                                PiduxRepo.qaCall = v
                                scope.launch { context.dataStore.edit { it[KEY_QA_CALL] = v } }
                            }
                            qaMenu = null
                        })
                }
            }

            Spacer(Modifier.height(8.dp))
            HorizontalDivider()
            Spacer(Modifier.height(8.dp))

            // ---------------- updates ----------------
            val info by PiduxRepo.updateInfo.collectAsState()
            Text("Updates", style = MaterialTheme.typography.titleMedium)
            Text(
                "Track tagged releases, or every new build from main.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant
            )
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                FilterChip(
                    selected = PiduxRepo.updateChannel == "releases",
                    onClick = {
                        PiduxRepo.updateChannel = "releases"
                        scope.launch {
                            context.dataStore.edit { it[KEY_CHANNEL] = "releases" }
                            PiduxRepo.checkForUpdate(force = true)
                        }
                    },
                    label = { Text("releases") }
                )
                FilterChip(
                    selected = PiduxRepo.updateChannel == "main",
                    onClick = {
                        PiduxRepo.updateChannel = "main"
                        scope.launch {
                            context.dataStore.edit { it[KEY_CHANNEL] = "main" }
                            PiduxRepo.checkForUpdate(force = true)
                        }
                    },
                    label = { Text("main") }
                )
                OutlinedButton(onClick = { scope.launch { PiduxRepo.checkForUpdate(force = true) } }) {
                    Text("check now")
                }
            }
            // daemon self-update channel — same rolling-main option as the
            // APK; the daemon installs the rolling build's daemon tarball.
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalAlignment = Alignment.CenterVertically) {
                Text("daemon",
                    style = MaterialTheme.typography.labelLarge,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
                FilterChip(
                    selected = PiduxRepo.daemonChannel == "releases",
                    onClick = {
                        PiduxRepo.daemonChannel = "releases"
                        scope.launch {
                            context.dataStore.edit { it[KEY_DAEMON_CHANNEL] = "releases" }
                            configs.filter { it.usable }.forEach { cfg ->
                                updStates[cfg.id] = runCatching {
                                    PiduxRepo.apiFor(cfg.id).updateStatus(refresh = true, channel = "releases")
                                }.getOrNull()
                            }
                        }
                    },
                    label = { Text("releases") }
                )
                FilterChip(
                    selected = PiduxRepo.daemonChannel == "main",
                    onClick = {
                        PiduxRepo.daemonChannel = "main"
                        scope.launch {
                            context.dataStore.edit { it[KEY_DAEMON_CHANNEL] = "main" }
                            configs.filter { it.usable }.forEach { cfg ->
                                updStates[cfg.id] = runCatching {
                                    PiduxRepo.apiFor(cfg.id).updateStatus(refresh = true, channel = "main")
                                }.getOrNull()
                            }
                        }
                    },
                    label = { Text("main") }
                )
            }
            info?.let { u ->
                if (u.available) {
                    // Same in-app path as the session-list banner — the
                    // browser hop lived here and kept surprising people
                    // who updated from Settings.
                    val dl by dev.pidux.update.Updater.state.collectAsState()
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(8.dp)
                    ) {
                        Text(
                            when (val d = dl) {
                                is dev.pidux.update.UpdateDownload.Downloading ->
                                    "downloading ${d.percent}%…"
                                is dev.pidux.update.UpdateDownload.Ready ->
                                    "${d.archiveVersion} ready to install"
                                is dev.pidux.update.UpdateDownload.Failed ->
                                    "failed: ${d.message}"
                                else ->
                                    "${if (u.channel == "main") "New build" else "New version"} ${u.label} available"
                            },
                            style = MaterialTheme.typography.bodyMedium,
                            color = MaterialTheme.colorScheme.primary,
                            modifier = Modifier.weight(1f)
                        )
                        when (val d = dl) {
                            is dev.pidux.update.UpdateDownload.Ready -> TextButton(onClick = {
                                if (!dev.pidux.update.Updater.canInstall(context))
                                    context.startActivity(
                                        dev.pidux.update.Updater.installPermissionIntent(context))
                                else dev.pidux.update.Updater.install(context, d.file)
                            }) { Text(if (dev.pidux.update.Updater.canInstall(context)) "install" else "allow installs") }
                            is dev.pidux.update.UpdateDownload.Failed -> TextButton(onClick = {
                                scope.launch { dev.pidux.update.Updater.download(context, u.url, u.label) }
                            }) { Text("retry") }
                            is dev.pidux.update.UpdateDownload.Downloading -> {}
                            else -> TextButton(onClick = {
                                scope.launch { dev.pidux.update.Updater.download(context, u.url, u.label) }
                            }) { Text("update") }
                        }
                    }
                } else {
                    Text(
                        "up to date (${BuildConfig.VERSION_NAME} · git ${BuildConfig.GIT_HASH})",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.outline
                    )
                }
            }

            Spacer(Modifier.height(8.dp))
            HorizontalDivider()
            Spacer(Modifier.height(8.dp))

            // ---------------- notifications ----------------
            Text("Display", style = MaterialTheme.typography.titleMedium)
            ListItem(
                headlineContent = { Text("Display options") },
                supportingContent = { Text("message bubbles, links and background colors") },
                trailingContent = { Text("›", style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant) },
                modifier = Modifier.clickable { onDisplay?.invoke() },
            )

            // ---------------- voice (own page) ----------------
            val tts by PiduxRepo.tts.collectAsState()
            Spacer(Modifier.height(8.dp))
            HorizontalDivider()
            Spacer(Modifier.height(8.dp))
            ListItem(
                headlineContent = { Text("Voice") },
                supportingContent = {
                    Text(if (tts.enabled) "on — replies read with your TTS server"
                         else "read assistant replies with your own TTS server")
                },
                trailingContent = { Text("›", style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant) },
                modifier = Modifier.clickable { onVoice?.invoke() },
            )

            // ---------------- subagents (own page) ----------------
            Spacer(Modifier.height(8.dp))
            HorizontalDivider()
            Spacer(Modifier.height(8.dp))
            ListItem(
                headlineContent = { Text("Subagents") },
                supportingContent = { Text("which model each background subagent runs on") },
                trailingContent = { Text("›", style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant) },
                modifier = Modifier.clickable { onSubagents?.invoke() },
            )

            Text("Notifications", style = MaterialTheme.typography.titleMedium)
            Text(
                "Delivered while pidux holds its connection (app backgrounded is fine). " +
                    "silent = no sound or heads-up · urgent = heads-up over other apps. " +
                    "System settings can tune each channel further.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant
            )
            Spacer(Modifier.height(4.dp))
            val policy by PiduxRepo.notifPolicy.collectAsState()
            NotifEventRow(
                "Agent finished", "When an agent completes a turn",
                policy.done, policy.urgDone,
                onEnabled = { v ->
                    PiduxRepo.setNotifPolicy(policy.copy(done = v))
                    scope.launch { context.dataStore.edit { it[KEY_NOTIF_DONE] = v } }
                },
                onUrgency = { v ->
                    PiduxRepo.setNotifPolicy(policy.copy(urgDone = v))
                    scope.launch { context.dataStore.edit { it[KEY_URG_DONE] = v } }
                },
            )
            NotifEventRow(
                "Waiting for input", "When an agent asks a question and nobody answers",
                policy.input, policy.urgInput,
                onEnabled = { v ->
                    PiduxRepo.setNotifPolicy(policy.copy(input = v))
                    scope.launch { context.dataStore.edit { it[KEY_NOTIF_INPUT] = v } }
                },
                onUrgency = { v ->
                    PiduxRepo.setNotifPolicy(policy.copy(urgInput = v))
                    scope.launch { context.dataStore.edit { it[KEY_URG_INPUT] = v } }
                },
            )
            NotifEventRow(
                "Agent died", "When a hosted agent process exits unexpectedly",
                policy.error, policy.urgError,
                onEnabled = { v ->
                    PiduxRepo.setNotifPolicy(policy.copy(error = v))
                    scope.launch { context.dataStore.edit { it[KEY_NOTIF_ERROR] = v } }
                },
                onUrgency = { v ->
                    PiduxRepo.setNotifPolicy(policy.copy(urgError = v))
                    scope.launch { context.dataStore.edit { it[KEY_URG_ERROR] = v } }
                },
            )

            Spacer(Modifier.height(8.dp))
            HorizontalDivider()
            Spacer(Modifier.height(4.dp))
            Text(
                "pidux v${BuildConfig.VERSION_NAME} (build ${BuildConfig.VERSION_CODE}) · " +
                    "git ${BuildConfig.GIT_HASH} · built ${BuildConfig.BUILD_TIME}",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.outline
            )
            Text(
                "servers: ${configs.count { it.usable }} · " +
                    "ws: ${configs.count { connStates[it.id] == true }} connected",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.outline
            )
        }
    }

    // ---------------- server edit dialog ----------------
    editing?.let { target ->
        var name by remember(target.id) { mutableStateOf(target.name) }
        var server by remember(target.id) { mutableStateOf(target.baseUrl) }
        var token by remember(target.id) { mutableStateOf(target.token) }
        var cfId by remember(target.id) { mutableStateOf(target.cfClientId) }
        var cfSecret by remember(target.id) { mutableStateOf(target.cfClientSecret) }
        var status by remember(target.id) { mutableStateOf<String?>(null) }
        var testing by remember(target.id) { mutableStateOf(false) }

        AlertDialog(
            onDismissRequest = { editing = null },
            title = { Text(if (isNew) "Add server" else "Edit server") },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    OutlinedTextField(
                        value = name, onValueChange = { name = it },
                        label = { Text("Label (optional)") },
                        singleLine = true, modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = server, onValueChange = { server = it },
                        label = { Text("Server (host:port or http://…)") },
                        singleLine = true, modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = token, onValueChange = { token = it },
                        label = { Text("Token") },
                        singleLine = true, modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = cfId, onValueChange = { cfId = it },
                        label = { Text("Cloudflare Access Client ID (optional)") },
                        singleLine = true, modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = cfSecret, onValueChange = { cfSecret = it },
                        label = { Text("Cloudflare Access Client Secret (optional)") },
                        singleLine = true, visualTransformation = PasswordVisualTransformation(),
                        modifier = Modifier.fillMaxWidth(),
                    )
                    status?.let {
                        Text(it, style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.primary)
                    }
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        OutlinedButton(onClick = {
                            testing = true; status = "testing…"
                            scope.launch {
                                status = if (PiduxApi(server.trim(), token.trim(), cfId.trim(), cfSecret.trim()).health())
                                    "connected ✓" else "unreachable ✗"
                                testing = false
                            }
                        }, enabled = !testing) { Text("Test") }
                        if (!isNew) {
                            OutlinedButton(onClick = {
                                onSave(configs.filterNot { it.id == target.id })
                                editing = null
                            }) {
                                Icon(Icons.Filled.Delete, null,
                                    tint = MaterialTheme.colorScheme.error,
                                    modifier = Modifier.size(16.dp))
                                Spacer(Modifier.width(4.dp))
                                Text("Delete")
                            }
                        }
                    }
                }
            },
            confirmButton = {
                Button(onClick = {
                    val trimmed = server.trim()
                    val updated = if (isNew) {
                        configs + newServerConfig(trimmed, token.trim(), name.trim(), configs,
                            cfId.trim(), cfSecret.trim())
                    } else {
                        // keep the id (identity) stable when host didn't change
                        val id = if (trimmed == target.baseUrl) target.id
                                 else newServerConfig(trimmed, token.trim(), existing = configs).id
                        configs.map {
                            if (it.id == target.id)
                                it.copy(id = id, name = name.trim(), baseUrl = trimmed, token = token.trim(),
                                    cfClientId = cfId.trim(), cfClientSecret = cfSecret.trim())
                            else it
                        }
                    }
                    onSave(updated)
                    editing = null
                }) { Text(if (isNew) "Add" else "Save") }
            },
            dismissButton = { TextButton(onClick = { editing = null }) { Text("Cancel") } },
        )
    }

    // ---------------- daemon self-update dialog ----------------
    updateFor?.let { cfg ->
        val api = PiduxRepo.apiFor(cfg.id)
        var st by remember(cfg.id) { mutableStateOf(updStates[cfg.id]) }
        var phase by remember(cfg.id) { mutableStateOf("confirm") } // confirm|applying|awaiting|done|failed
        var msg by remember(cfg.id) { mutableStateOf<String?>(null) }
        AlertDialog(
            onDismissRequest = { if (phase != "applying" && phase != "awaiting") updateFor = null },
            title = { Text("Update daemon") },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text("${cfg.shortName} · ${cfg.baseUrl}",
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                    st?.let {
                        Text("running ${it.current}  ·  latest release ${it.latest}",
                            style = MaterialTheme.typography.bodyLarge)
                    }
                    when (phase) {
                        "applying" -> Text("downloading & installing… (sessions will resume)")
                        "awaiting" -> Text("waiting for the daemon to come back…")
                        "done" -> Text("updated ✓ ${st?.latest ?: ""}",
                            color = MaterialTheme.colorScheme.primary)
                        "failed" -> Text(msg ?: "update failed",
                            color = MaterialTheme.colorScheme.error)
                        else -> {
                            st?.let { s ->
                                if (!s.supported) {
                                    Text("automatic update unavailable: ${s.reason}",
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.error)
                                }
                            }
                            Text(
                                "The daemon downloads the official release, validates it, " +
                                    "replaces its binary and restarts. Hosted sessions resume " +
                                    "automatically; a few seconds of downtime.",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
            },
            confirmButton = {
                val s = st
                when {
                    phase == "confirm" && s != null && s.available && s.supported ->
                        Button(onClick = {
                            phase = "applying"
                            scope.launch {
                                runCatching { api.updateApply(s.latest, PiduxRepo.daemonChannel) }
                                    .onFailure { phase = "failed"; msg = it.message }
                                    .onSuccess {
                                        phase = "awaiting"
                                        delay(6000) // restart grace (RestartSec=3)
                                        var back = false
                                        var tries = 0
                                        while (!back && tries < 20) {
                                            delay(2000); back = api.health(); tries++
                                        }
                                        if (back) {
                                            val fresh = runCatching { api.updateStatus(true, PiduxRepo.daemonChannel) }.getOrNull()
                                            updStates[cfg.id] = fresh; st = fresh
                                            phase = "done"
                                        } else {
                                            phase = "failed"; msg = "daemon did not come back (~45s)"
                                        }
                                    }
                            }
                        }) { Text("Update to ${s.latest}") }
                    phase == "confirm" -> Button(onClick = { updateFor = null }) { Text("Close") }
                    else -> TextButton(onClick = { updateFor = null }) { Text("Close") }
                }
            },
            dismissButton = {
                if (phase == "confirm") TextButton(onClick = { updateFor = null }) { Text("Cancel") }
            },
        )
    }
}

/** Small pill showing the daemon's running version; tappable when an update
 *  is available (primary = "go get it"). */
@Composable
private fun VersionBadge(label: String, primary: Boolean, onClick: (() -> Unit)?) {
    Surface(
        color = if (primary) MaterialTheme.colorScheme.primaryContainer
                else MaterialTheme.colorScheme.surfaceVariant,
        shape = RoundedCornerShape(50),
        modifier = Modifier
            .padding(start = 8.dp)
            .then(if (onClick != null) Modifier.clickable { onClick() } else Modifier),
    ) {
        Text(
            label,
            style = MaterialTheme.typography.labelSmall,
            color = if (primary) MaterialTheme.colorScheme.onPrimaryContainer
                    else MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.padding(horizontal = 8.dp, vertical = 3.dp),
        )
    }
}

/** One row of the notification policy: event switch + urgency chips. */
@Composable
private fun NotifEventRow(
    label: String,
    desc: String,
    enabled: Boolean,
    urgency: Int,
    onEnabled: (Boolean) -> Unit,
    onUrgency: (Int) -> Unit,
) {
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        Column(Modifier.weight(1f)) {
            Text(label, style = MaterialTheme.typography.bodyLarge)
            Text(desc, style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
        Switch(checked = enabled, onCheckedChange = onEnabled)
    }
    if (enabled) Row(
        horizontalArrangement = Arrangement.spacedBy(8.dp),
        modifier = Modifier.padding(start = 4.dp, bottom = 6.dp),
    ) {
        listOf(0 to "silent", 1 to "normal", 2 to "urgent").forEach { (v, n) ->
            FilterChip(
                selected = urgency == v,
                onClick = { onUrgency(v) },
                label = { Text(n, style = MaterialTheme.typography.labelMedium) },
            )
        }
    }
}

// ── Display options: chat palette overrides ──────────────────────────────
//
// Colors are stored as hex strings in DataStore (absent = follow the
// Material theme) and mirrored into PiduxRepo.chatPalette so every open
// surface recomposes immediately after an edit.

private data class ColorItem(
    val label: String,
    val sub: String,
    val get: (PiduxRepo.ChatPalette) -> String?,
)

@OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)
@Composable
fun VoiceScreen(onBack: () -> Unit) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val tts by PiduxRepo.tts.collectAsState()          // this device only
    val servers by PiduxRepo.serverConfigs.collectAsState()
    val serverId = remember { mutableStateOf(servers.firstOrNull { it.usable }?.id) }
    if (serverId.value == null) serverId.value = servers.firstOrNull { it.usable }?.id
    val server = servers.firstOrNull { it.id == serverId.value }

    // The server-side config mirror (GET /api/tts/config). Editing here
    // writes to the daemon: one voice, one endpoint, one cache for every
    // device talking to this server.
    var loaded by remember { mutableStateOf(false) }
    var tokenSet by remember { mutableStateOf(false) }
    var url by remember { mutableStateOf("") }
    var token by remember { mutableStateOf("") }
    var voice by remember { mutableStateOf("") }
    var rewrite by remember { mutableStateOf(true) }
    var prefetch by remember { mutableStateOf(true) }
    var promptDraft by remember { mutableStateOf("") }
    var vProvider by remember { mutableStateOf("") }
    var vModel by remember { mutableStateOf("") }
    var saving by remember { mutableStateOf(false) }

    LaunchedEffect(serverId.value) {
        val s = server ?: return@LaunchedEffect
        loaded = false
        val c = PiduxRepo.apiFor(s.id).ttsConfig()
        tokenSet = c?.tokenSet == true
        url = c?.url ?: ""
        voice = c?.voice ?: ""
        rewrite = c?.rewrite ?: true
        prefetch = c?.prefetch ?: true
        promptDraft = c?.rewritePrompt ?: ""
        vProvider = c?.voiceProvider ?: ""
        vModel = c?.voiceModel ?: ""
        token = ""
        loaded = true
    }

    Scaffold(
        topBar = {
            TopAppBar(title = { Text("Voice") }, navigationIcon = {
                IconButton(onClick = onBack) {
                    Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back")
                }
            })
        },
    ) { pad ->
        Column(
            Modifier.fillMaxSize().padding(pad).padding(24.dp)
                .verticalScroll(rememberScrollState()),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            ListItem(
                headlineContent = { Text("Speak replies on this device") },
                supportingContent = { Text("shows the speaker button on assistant replies; " +
                    "the voice itself is configured on the server below") },
                trailingContent = {
                    Switch(checked = tts.enabled, onCheckedChange = { v ->
                        PiduxRepo.setTts(tts.copy(enabled = v))
                    })
                },
            )
            if (tts.enabled) {
                ListItem(
                    headlineContent = { Text("My speed") },
                    supportingContent = {
                        Column {
                            Text("%s× — personal override; 1.00× uses the server's speed"
                                .format("%.2f".format(tts.speed)))
                            Slider(
                                value = tts.speed,
                                onValueChange = { PiduxRepo.setTts(tts.copy(speed = it)) },
                                valueRange = 0.5f..2f,
                                steps = 29,
                            )
                        }
                    },
                )

                HorizontalDivider(Modifier.padding(vertical = 8.dp))
                Text(
                    "Server speech (shared by all your devices connected to " +
                        (server?.shortName ?: "the server") + ")",
                    style = MaterialTheme.typography.titleSmall,
                )
                if (server == null) {
                    Text("No configured server to talk to — add one in Settings first.",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                    return@Column
                }
                if (!loaded) {
                    LinearProgressIndicator(Modifier.fillMaxWidth())
                    return@Column
                }
                Text(
                    "OpenAI-style endpoint: the daemon POSTs {\"input\": text} and caches " +
                        "the audio it gets back. Anything self-hosted that answers that " +
                        "shape works (e.g. the lab Kokoro server).",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = url,
                    onValueChange = { url = it },
                    label = { Text("Speech endpoint (on the server)") },
                    placeholder = { Text("http://10.10.199.51:8766/v1/audio/speech") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = token,
                    onValueChange = { token = it },
                    label = { Text(if (tokenSet) "Token — stored \u2713 (blank keeps it)"
                                   else "Token (optional)") },
                    singleLine = true,
                    visualTransformation = PasswordVisualTransformation(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(6.dp))
                OutlinedTextField(
                    value = voice,
                    onValueChange = { voice = it },
                    label = { Text("Voice (optional)") },
                    placeholder = { Text("server default — e.g. af_heart") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(6.dp))
                ListItem(
                    headlineContent = { Text("LLM speech rewrite") },
                    supportingContent = {
                        Text("the server's pi rewrites replies into natural narration before " +
                            "speaking — drops markdown, reads out symbols; costs a model call")
                    },
                    trailingContent = { Switch(checked = rewrite, onCheckedChange = { rewrite = it }) },
                )
                ListItem(
                    headlineContent = { Text("Pre-synthesize replies") },
                    supportingContent = {
                        Text("the server synthesises every reply as it lands, so the speaker " +
                            "is instant on every device — off if your engine bills per request")
                    },
                    trailingContent = { Switch(checked = prefetch, onCheckedChange = { prefetch = it }) },
                )
                // Voice-call model: calls feel laggy when the session runs
                // a big reasoning model; a snappy cheap one keeps the
                // conversation flowing. The session's real model is
                // restored on hang-up, so the recap is written by it.
                ListItem(
                    headlineContent = { Text("Voice-call model") },
                    supportingContent = {
                        Text("calls switch the session to this model for snappy back-and-forth " +
                            "and restore the original on hang-up — blank keeps the current model")
                    },
                )
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedTextField(
                        value = vProvider,
                        onValueChange = { vProvider = it },
                        label = { Text("Provider") },
                        placeholder = { Text("openai") },
                        singleLine = true,
                        modifier = Modifier.weight(1f),
                    )
                    OutlinedTextField(
                        value = vModel,
                        onValueChange = { vModel = it },
                        label = { Text("Model id") },
                        placeholder = { Text("gpt-5.4-mini") },
                        singleLine = true,
                        modifier = Modifier.weight(1.4f),
                    )
                }
                Spacer(Modifier.height(6.dp))
                if (rewrite) {
                    OutlinedTextField(
                        value = promptDraft,
                        onValueChange = { promptDraft = it },
                        label = { Text("Rewrite prompt") },
                        supportingText = {
                            Text("how the server's pi should turn a reply into speech — " +
                                "tighten it here if the narration rambles; blank uses the " +
                                "built-in default")
                        },
                        minLines = 6,
                        maxLines = 14,
                        modifier = Modifier.fillMaxWidth(),
                    )
                }
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    Button(onClick = {
                        val a = PiduxRepo.apiFor(server.id)
                        saving = true
                        scope.launch {
                            val ok = a.ttsConfigSet(dev.pidux.api.TtsServerCfg(
                                enabled = true,
                                url = url.trim(),
                                token = token.ifBlank { null },
                                voice = voice.trim(),
                                rewrite = rewrite,
                                rewritePrompt = promptDraft,
                                prefetch = prefetch,
                                voiceProvider = vProvider.trim(),
                                voiceModel = vModel.trim(),
                            ))
                            saving = false
                            if (ok) {
                                token = ""
                                tokenSet = token.isNotBlank() || tokenSet
                                // server voice/endpoint may have changed — local
                                // audio keyed off the old sound is stale
                                dev.pidux.ui.Tts.clearAll(context)
                                android.widget.Toast.makeText(context,
                                    "Saved to server — every device speaks with this voice now",
                                    android.widget.Toast.LENGTH_SHORT).show()
                            } else {
                                android.widget.Toast.makeText(context,
                                    "Couldn't reach the server to save",
                                    android.widget.Toast.LENGTH_SHORT).show()
                            }
                        }
                    }, enabled = !saving && url.isNotBlank()) {
                        if (saving) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                        else Text("Save to server")
                    }
                    TextButton(onClick = {
                        val a = PiduxRepo.apiFor(server.id)
                        scope.launch {
                            dev.pidux.ui.Tts.busy.value = "test"
                            val t = "Hello from pidux. This voice is configured on the server, " +
                                "so every device you sign in from hears the same thing."
                            val bytes = a.ttsSpeak(t, tts.speed.takeIf { it > 0f && it != 1f })
                            dev.pidux.ui.Tts.busy.value = null
                            val k = dev.pidux.ui.Tts.key(t, tts.speed)
                            val f = bytes?.let { dev.pidux.ui.Tts.store(context, k, null, it) }
                            if (f != null) dev.pidux.ui.Tts.play(k, f)
                            else android.widget.Toast.makeText(context,
                                "TTS request failed — check the endpoint and that the engine is up",
                                android.widget.Toast.LENGTH_SHORT).show()
                        }
                    }) { Text("Test voice") }
                }
            }
        }
    }
}

@OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)
@Composable
fun SubagentsScreen(onBack: () -> Unit) {
    val scope = rememberCoroutineScope()
    val servers by PiduxRepo.serverConfigs.collectAsState()
    val serverId = remember { mutableStateOf(servers.firstOrNull { it.usable }?.id) }
    if (serverId.value == null) serverId.value = servers.firstOrNull { it.usable }?.id
    val server = servers.firstOrNull { it.id == serverId.value }

    // The mapping is server-owned (GET/PUT /api/subagents/config): one table
    // for every device and every pi process dispatching children.
    data class ProfileRow(val name: String, val spec: String)
    var saved by remember { mutableStateOf<dev.pidux.api.SubagentCfg?>(null) }
    var rows by remember { mutableStateOf<List<ProfileRow>>(emptyList()) }
    var agentSel by remember { mutableStateOf<Map<String, String>>(emptyMap()) } // "" = built-in default
    var saving by remember { mutableStateOf(false) }
    var status by remember { mutableStateOf<String?>(null) }

    LaunchedEffect(serverId.value) {
        val s = server ?: return@LaunchedEffect
        val c = PiduxRepo.apiFor(s.id).subagentConfig() ?: return@LaunchedEffect
        saved = c
        rows = c.profiles.entries.sortedBy { it.key }.map { ProfileRow(it.key, it.value) }
        agentSel = c.agents
        status = null
    }

    Scaffold(topBar = {
        TopAppBar(title = { Text("Subagents") }, navigationIcon = {
            IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back") }
        })
    }) { pad ->
        Column(
            Modifier.fillMaxSize().padding(pad).padding(24.dp).verticalScroll(rememberScrollState()),
            verticalArrangement = Arrangement.spacedBy(16.dp),
        ) {
            Text(
                "Which model each kind of background subagent runs on. A profile is a name " +
                    "(quick, default, deep, ...) mapped to a provider/model spec. Dispatch with " +
                    "model=\"quick\" to override per run.",
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            Text("Profiles", style = MaterialTheme.typography.titleMedium)
            rows.forEachIndexed { i, row ->
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedTextField(
                        value = row.name, singleLine = true, label = { Text("name") },
                        modifier = Modifier.weight(0.8f),
                        onValueChange = { rows = rows.mapIndexed { j, r -> if (j == i) r.copy(name = it) else r } },
                    )
                    OutlinedTextField(
                        value = row.spec, singleLine = true, label = { Text("provider/model") },
                        modifier = Modifier.weight(1.6f),
                        onValueChange = { rows = rows.mapIndexed { j, r -> if (j == i) r.copy(spec = it) else r } },
                    )
                    IconButton(onClick = { rows = rows.filterIndexed { j, _ -> j != i } }) {
                        Icon(Icons.Default.Delete, "Remove profile")
                    }
                }
            }
            TextButton(onClick = { rows = rows + ProfileRow("new-profile", "") }) {
                Icon(Icons.Default.Add, null); Text("Add profile")
            }

            Text("Default profile per agent", style = MaterialTheme.typography.titleMedium)
            listOf("scout", "reviewer", "researcher").forEach { agent ->
                var menu by remember(agent) { mutableStateOf(false) }
                val sel = agentSel[agent] ?: ""
                val resolved = rows.firstOrNull { it.name == sel }?.spec
                Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text(agent, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f))
                        Box {
                            TextButton(onClick = { menu = true }) {
                                Text(if (sel.isBlank()) "built-in default" else sel + "  ▾")
                            }
                            DropdownMenu(expanded = menu, onDismissRequest = { menu = false }) {
                                DropdownMenuItem(text = { Text("built-in default") }, onClick = {
                                    agentSel = agentSel + (agent to ""); menu = false
                                })
                                rows.filter { it.name.isNotBlank() }.forEach { r ->
                                    DropdownMenuItem(text = { Text(r.name) }, onClick = {
                                        agentSel = agentSel + (agent to r.name); menu = false
                                    })
                                }
                            }
                        }
                    }
                    Text(
                        if (resolved.isNullOrBlank()) "falls back to the built-in profile, then your model"
                        else "runs on $resolved",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }

            status?.let { Text(it, style = MaterialTheme.typography.bodyMedium) }
            Button(
                onClick = {
                    val s = server ?: return@Button
                    val bad = rows.firstOrNull { it.name.isBlank() || it.spec.isBlank() || !it.spec.contains('/') }
                    if (bad != null) {
                        status = "Every profile needs a name and a provider/model spec, e.g. spark/qwen3.8-sglang."
                        return@Button
                    }
                    saving = true; status = null
                    scope.launch {
                        val newProfiles = rows.associate { it.name to it.spec }
                        val old = saved
                        fun diff(new: Map<String, String>, oldMap: Map<String, String>): Map<String, String> =
                            (new.keys + oldMap.keys).toSortedSet().associateWith { k ->
                                when {
                                    new[k] == oldMap[k] -> return@associateWith null
                                    k in new -> new[k]!!
                                    else -> ""
                                }
                            }.filterValues { it != null }.mapValues { it.value!! }
                        val result = PiduxRepo.apiFor(s.id).subagentConfigSet(
                            profiles = diff(newProfiles, old?.profiles ?: emptyMap()),
                            agents = diff(agentSel.filterValues { it.isNotBlank() }, old?.agents ?: emptyMap()),
                        )
                        saving = false
                        if (result != null) {
                            saved = result
                            rows = result.profiles.entries.sortedBy { it.key }.map { ProfileRow(it.key, it.value) }
                            agentSel = result.agents
                            status = "Saved. New subagents pick this up immediately."
                        } else {
                            status = "Save failed — check the daemon is reachable."
                        }
                    }
                },
                enabled = !saving && saved != null,
            ) { Text(if (saving) "Saving…" else "Save") }
        }
    }
}

@OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)
@Composable
fun DisplayScreen(onBack: () -> Unit) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val pal by PiduxRepo.chatPalette.collectAsState()
    var editing by remember { mutableStateOf<ColorItem?>(null) }
    val items = listOf(
        ColorItem("User message bubble", "your side of the conversation") { it.userBubble },
        ColorItem("User link", "links inside your messages") { it.userLink },
        ColorItem("Assistant bubble", "agent side of the conversation") { it.asstBubble },
        ColorItem("Assistant link", "links and hrefs in replies") { it.asstLink },
        ColorItem("Chat background", "behind the message list") { it.background },
    )
    Scaffold(
        topBar = {
            TopAppBar(title = { Text("Display options") }, navigationIcon = {
                IconButton(onClick = onBack) {
                    Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back")
                }
            })
        },
    ) { pad ->
        Column(
            Modifier.fillMaxSize().padding(pad).padding(24.dp)
                .verticalScroll(rememberScrollState()),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Text(
                "Overrides apply to the chat screen. Leave a color unset to follow the theme.",
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            items.forEach { item ->
                val c = hexOrNull(item.get(pal))
                ListItem(
                    leadingContent = {
                        Surface(
                            Modifier.size(26.dp),
                            shape = androidx.compose.foundation.shape.CircleShape,
                            color = c ?: MaterialTheme.colorScheme.surfaceVariant,
                            border = if (c == null) null
                                     else androidx.compose.foundation.BorderStroke(
                                         1.dp, MaterialTheme.colorScheme.outline),
                        ) {}
                    },
                    headlineContent = { Text(item.label) },
                    supportingContent = {
                        Text(item.sub + " · " + (item.get(pal)?.uppercase() ?: "theme default"))
                    },
                    modifier = Modifier.clickable { editing = item },
                )
            }
        }
    }
    editing?.let { item ->
        ColorPickerDialog(
            label = item.label,
            initial = item.get(pal),
            onDismiss = { editing = null },
            onApply = { hex ->
                editing = null
                scope.launch {
                    context.dataStore.edit { p ->
                        when (item.label) {
                            "User message bubble" -> if (hex == null) p.remove(KEY_COL_USER_BUBBLE) else p[KEY_COL_USER_BUBBLE] = hex
                            "User link" -> if (hex == null) p.remove(KEY_COL_USER_LINK) else p[KEY_COL_USER_LINK] = hex
                            "Assistant bubble" -> if (hex == null) p.remove(KEY_COL_ASST_BUBBLE) else p[KEY_COL_ASST_BUBBLE] = hex
                            "Assistant link" -> if (hex == null) p.remove(KEY_COL_ASST_LINK) else p[KEY_COL_ASST_LINK] = hex
                            else -> if (hex == null) p.remove(KEY_COL_CHAT_BG) else p[KEY_COL_CHAT_BG] = hex
                        }
                    }
                    PiduxRepo.setChatPalette(when (item.label) {
                        "User message bubble" -> pal.copy(userBubble = hex)
                        "User link" -> pal.copy(userLink = hex)
                        "Assistant bubble" -> pal.copy(asstBubble = hex)
                        "Assistant link" -> pal.copy(asstLink = hex)
                        else -> pal.copy(background = hex)
                    })
                }
            },
        )
    }
}

@OptIn(androidx.compose.foundation.layout.ExperimentalLayoutApi::class)
@Composable
private fun ColorPickerDialog(
    label: String,
    initial: String?,
    onDismiss: () -> Unit,
    onApply: (String?) -> Unit,
) {
    var hex by remember { mutableStateOf(initial ?: "") }
    val parsed = hexOrNull(hex)
    val presets = listOf(
        "#FF6750A4", "#FF4285F4", "#FF1A73E8", "#FF0B8043", "#FFEA4335", "#FFFBBC04",
        "#FF202124", "#FF282C36", "#FF1E1E2E", "#FF263238", "#FF37474F", "#FF455A64",
        "#FFFAFAFA", "#FFFFFFFF", "#FF000000", "#FF121212",
    )
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(label) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    presets.forEach { p ->
                        val c = hexOrNull(p) ?: Color.Transparent
                        Surface(
                            Modifier.size(30.dp).clickable { hex = p },
                            shape = androidx.compose.foundation.shape.CircleShape,
                            color = c,
                            border = androidx.compose.foundation.BorderStroke(
                                if (hex.equals(p, ignoreCase = true)) 3.dp else 1.dp,
                                MaterialTheme.colorScheme.outline),
                        ) {}
                    }
                }
                Row(verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                    Surface(
                        Modifier.size(34.dp),
                        shape = androidx.compose.foundation.shape.CircleShape,
                        color = parsed ?: MaterialTheme.colorScheme.surfaceVariant,
                        border = androidx.compose.foundation.BorderStroke(
                            1.dp, MaterialTheme.colorScheme.outline),
                    ) {}
                    OutlinedTextField(
                        value = hex, onValueChange = { hex = it.trim() }, singleLine = true,
                        label = { Text("hex — #RRGGBB or #AARRGGBB") },
                        isError = hex.isNotEmpty() && parsed == null,
                        modifier = Modifier.weight(1f),
                    )
                }
            }
        },
        confirmButton = {
            TextButton(
                onClick = { onApply(hex.ifEmpty { null }) },
                enabled = hex.isEmpty() || parsed != null,
            ) { Text("Apply") }
        },
        dismissButton = {
            Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                TextButton(onClick = onDismiss) { Text("Cancel") }
                TextButton(onClick = { onApply(null) }) { Text("Reset") }
            }
        },
    )
}
