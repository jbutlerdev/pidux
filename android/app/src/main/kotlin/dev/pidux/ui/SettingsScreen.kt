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
) {
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    val uriHandler = LocalUriHandler.current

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
                    Text(
                        "${if (u.channel == "main") "New build" else "New version"} ${u.label} available — tap to open",
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.primary,
                        modifier = Modifier.clickable { uriHandler.openUri(u.url.toString()) }
                    )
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
    val tts by PiduxRepo.tts.collectAsState()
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
                headlineContent = { Text("Text to speech") },
                supportingContent = { Text("read assistant replies with your own TTS server") },
                trailingContent = {
                    Switch(checked = tts.enabled, onCheckedChange = { v ->
                        scope.launch { context.dataStore.edit { it[KEY_TTS_ENABLED] = v } }
                        PiduxRepo.setTts(tts.copy(enabled = v))
                    })
                },
            )
            if (tts.enabled) {
                Text(
                    "OpenAI-style endpoint: pidux POSTs {\"input\": text} and plays the audio " +
                        "it gets back. Anything self-hosted that answers that shape works.",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Spacer(Modifier.height(4.dp))
                OutlinedTextField(
                    value = tts.url,
                    onValueChange = { v ->
                        PiduxRepo.setTts(tts.copy(url = v))
                        scope.launch { context.dataStore.edit { it[KEY_TTS_URL] = v } }
                    },
                    label = { Text("Speech endpoint") },
                    placeholder = { Text("https://tts.example.com/v1/audio/speech") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(6.dp))
                OutlinedTextField(
                    value = tts.token,
                    onValueChange = { v ->
                        PiduxRepo.setTts(tts.copy(token = v))
                        scope.launch { context.dataStore.edit { it[KEY_TTS_TOKEN] = v } }
                    },
                    label = { Text("Token (optional)") },
                    singleLine = true,
                    visualTransformation = PasswordVisualTransformation(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(6.dp))
                OutlinedTextField(
                    value = tts.voice,
                    onValueChange = { v ->
                        PiduxRepo.setTts(tts.copy(voice = v))
                        scope.launch { context.dataStore.edit { it[KEY_TTS_VOICE] = v } }
                    },
                    label = { Text("Voice (optional)") },
                    placeholder = { Text("server default — e.g. af_heart") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(6.dp))
                ListItem(
                    headlineContent = { Text("Speed") },
                    supportingContent = {
                        Column {
                            Text("how fast the voice reads — %s×".format("%.2f".format(tts.speed)))
                            Slider(
                                value = tts.speed,
                                onValueChange = { PiduxRepo.setTts(tts.copy(speed = it)) },
                                onValueChangeFinished = {
                                    val v = PiduxRepo.tts.value.speed
                                    scope.launch { context.dataStore.edit { it[KEY_TTS_SPEED] = v } }
                                },
                                valueRange = 0.5f..2f,
                                steps = 29,
                            )
                        }
                    },
                )
                ListItem(
                    headlineContent = { Text("LLM speech rewrite") },
                    supportingContent = {
                        Text("have your pi model rewrite replies into natural narration before " +
                            "speaking — drops markdown, reads out symbols; costs a model call")
                    },
                    trailingContent = {
                        Switch(checked = tts.rewrite, onCheckedChange = { v ->
                            scope.launch { context.dataStore.edit { it[KEY_TTS_REWRITE] = v } }
                            PiduxRepo.setTts(tts.copy(rewrite = v))
                        })
                    },
                )
                ListItem(
                    headlineContent = { Text("Pre-fetch replies") },
                    supportingContent = {
                        Text("synthesize every reply as it arrives, so the speaker is instant — " +
                            "off if your server bills per request")
                    },
                    trailingContent = {
                        Switch(checked = tts.prefetch, onCheckedChange = { v ->
                            scope.launch { context.dataStore.edit { it[KEY_TTS_PREFETCH] = v } }
                            PiduxRepo.setTts(tts.copy(prefetch = v))
                        })
                    },
                )
                if (tts.prefetch) {
                    var nText by remember(tts.cacheCount) { mutableStateOf(tts.cacheCount.toString()) }
                    OutlinedTextField(
                        value = nText,
                        onValueChange = { d ->
                            if (d.all { it.isDigit() } && d.length <= 2) {
                                nText = d
                                val v = d.toIntOrNull()?.coerceIn(1, 20)
                                if (v != null && v != tts.cacheCount) {
                                    PiduxRepo.setTts(tts.copy(cacheCount = v))
                                    scope.launch { context.dataStore.edit { it[KEY_TTS_CACHE_N] = v } }
                                }
                            }
                        },
                        label = { Text("Pre-cache messages") },
                        supportingText = {
                            Text("how many of the newest replies to prepare per conversation " +
                                "(the LLM rewrite runs only on the newest; archived " +
                                "conversations are wiped)")
                        },
                        singleLine = true,
                        keyboardOptions = androidx.compose.foundation.text.KeyboardOptions(
                            keyboardType = androidx.compose.ui.text.input.KeyboardType.Number),
                        modifier = Modifier.width(200.dp),
                    )
                    Spacer(Modifier.height(6.dp))
                }
                if (tts.rewrite) {
                    OutlinedTextField(
                        value = tts.rewritePrompt,
                        onValueChange = { v ->
                            PiduxRepo.setTts(tts.copy(rewritePrompt = v))
                            scope.launch { context.dataStore.edit { it[KEY_TTS_REWRITE_PROMPT] = v } }
                        },
                        label = { Text("Rewrite prompt") },
                        supportingText = {
                            Text("how your pi should turn a reply into speech — tighten it here " +
                                "if the narration rambles; blank uses the built-in default")
                        },
                        minLines = 6,
                        maxLines = 14,
                        modifier = Modifier.fillMaxWidth(),
                    )
                    Row {
                        TextButton(onClick = {
                            PiduxRepo.setTts(tts.copy(rewritePrompt = dev.pidux.ui.Tts.DEFAULT_REWRITE_PROMPT))
                            scope.launch { context.dataStore.edit {
                                it[KEY_TTS_REWRITE_PROMPT] = dev.pidux.ui.Tts.DEFAULT_REWRITE_PROMPT } }
                        }) { Text("Restore default") }
                        TextButton(onClick = {
                            PiduxRepo.setTts(tts.copy(rewritePrompt = ""))
                            scope.launch { context.dataStore.edit { it[KEY_TTS_REWRITE_PROMPT] = "" } }
                        }) { Text("Use server default") }
                    }
                }
                TextButton(onClick = {
                    scope.launch {
                        dev.pidux.ui.Tts.busy.value = "test"
                        val t = "Hello from pidux. Dictation and voice replies, right in the chat."
                        val k = dev.pidux.ui.Tts.key(tts.url, t, tts.speed)
                        val f = dev.pidux.ui.Tts.fetch(context, PiduxRepo.tts.value, t, k)
                        dev.pidux.ui.Tts.busy.value = null
                        if (f != null) dev.pidux.ui.Tts.play(k, f)
                        else android.widget.Toast.makeText(context,
                            "TTS request failed — check the endpoint",
                            android.widget.Toast.LENGTH_SHORT).show()
                    }
                }) { Text("Test voice") }
            }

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
