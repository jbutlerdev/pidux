package dev.pidux

import android.Manifest
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.*
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.unit.dp
import androidx.navigation.NavHostController
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import androidx.navigation.navArgument
import androidx.datastore.preferences.core.edit
import dev.pidux.repo.PiduxRepo
import dev.pidux.repo.ServerConfig
import dev.pidux.repo.decodeServers
import dev.pidux.repo.newServerConfig
import dev.pidux.repo.persistServers
import dev.pidux.ui.ChatScreen
import dev.pidux.ui.NewSessionScreen
import dev.pidux.ui.SessionListScreen
import dev.pidux.ui.SettingsScreen
import dev.pidux.ui.DisplayScreen
import dev.pidux.ui.VoiceScreen
import dev.pidux.ui.SubagentsScreen
import dev.pidux.ui.EditorScreen
import dev.pidux.svc.PiduxService
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch

private val Green = Color(0xFF2E7D32)
private val Blue = Color(0xFF1E6FE0)

private val DarkColors = darkColorScheme(primary = Blue, secondary = Green)
private val LightColors = lightColorScheme(primary = Blue, secondary = Green)

@Composable
fun PiduxTheme(content: @Composable () -> Unit) {
    MaterialTheme(
        colorScheme = if (isSystemInDarkTheme()) DarkColors else LightColors,
        content = content
    )
}

class MainActivity : ComponentActivity() {

    // Lock-screen / launcher / Assistant entry points. PiduxService posts
    // "pidux_action" on the notification actions; the static app shortcuts
    // (res/xml/shortcuts.xml) come in as intent actions instead.
    private val launchAction = kotlinx.coroutines.flow.MutableStateFlow<String?>(null)

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        launchAction.value = intentAction(intent)
        applyLockScreenFlags(intent)
    }

    // Over-lock-screen call: answering should not cost a PIN. The flags
    // are applied only for a call launch and cleared otherwise, so the
    // rest of the app still sits behind the keyguard — and the agent
    // cannot be prompted until this activity is really visible anyway.
    private fun applyLockScreenFlags(i: Intent?) {
        when (intentAction(i)) {
            "call" -> {
                setShowWhenLocked(true)
                setTurnScreenOn(true)
            }
            else -> {
                setShowWhenLocked(false)
                setTurnScreenOn(false)
            }
        }
    }

    private fun intentAction(i: Intent?): String? = when (i?.getStringExtra("pidux_action")) {
        "call", "prompt" -> i.getStringExtra("pidux_action")
        else -> when (i?.action) {
            "dev.pidux.action.CALL" -> "call"
            "dev.pidux.action.PROMPT" -> "prompt"
            else -> null
        }
    }

    // "<serverId>::<sessionId>" → fixed-conversation quick-access target
    // (serverIds contain slashes, so split on the :: not a /).
    private fun qaSession(v: String): Pair<String, String>? =
        if (v.contains("::")) v.substringBeforeLast("::") to v.substringAfterLast("::") else null

    // "Voice call" means the server you last called, so one tap lands on
    // the daemon you actually talk to; falls back to first usable.
    private fun preferredCallServer(): String? {
        val cfgs = PiduxRepo.serverConfigs.value
        val last = getSharedPreferences("pidux", MODE_PRIVATE).getString("last_call_server", null)
        return cfgs.firstOrNull { it.id == last && it.usable }?.id
            ?: cfgs.firstOrNull { it.usable }?.id ?: cfgs.firstOrNull()?.id
    }

    private fun requestDozeExemptionOnce() {
        val prefs = getSharedPreferences("pidux", MODE_PRIVATE)
        if (prefs.getBoolean("asked_doze", false)) return
        val pm = getSystemService(POWER_SERVICE) as android.os.PowerManager
        if (pm.isIgnoringBatteryOptimizations(packageName)) {
            prefs.edit().putBoolean("asked_doze", true).apply()
            return
        }
        prefs.edit().putBoolean("asked_doze", true).apply()
        // A frozen process is the #1 cause of "both servers offline, recovers
        // slowly": Doze stops the reconnect loops mid-flight. Ask once.
        runCatching {
            startActivity(
                Intent(android.provider.Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
                       Uri.parse("package:$packageName"))
            )
        }
    }

    // Notification suppression gate: the service uses this (together with
    // ChatScreen's openSession) to skip events the user is already seeing.
    override fun onStart() {
        super.onStart()
        PiduxRepo.appResumed = true
    }

    override fun onStop() {
        super.onStop()
        PiduxRepo.appResumed = false
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        launchAction.value = intentAction(intent)
        applyLockScreenFlags(intent)
        requestDozeExemptionOnce()
        enableEdgeToEdge()
        setContent {
            PiduxTheme {
                val scope = rememberCoroutineScope()
                var configured by remember { mutableStateOf<Boolean?>(null) }
                var startAt by remember { mutableStateOf<String?>(null) }
                var actionAt by remember { mutableStateOf<String?>(null) }
                LaunchedEffect(Unit) { launchAction.collect { actionAt = it } }

                LaunchedEffect(Unit) {
                    val prefs = dataStore.data.first()
                    var servers = decodeServers(prefs[KEY_SERVERS])
                    if (servers.isEmpty()) {
                        // migrate single-server config
                        val server = prefs[KEY_SERVER] ?: ""
                        val token = prefs[KEY_TOKEN] ?: ""
                        if (server.isNotBlank() && token.isNotBlank()) {
                            servers = listOf(newServerConfig(server, token))
                            persistServers(this@MainActivity, servers)
                        }
                    }
                    PiduxRepo.configure(servers)
                    PiduxRepo.updateChannel = prefs[KEY_CHANNEL] ?: "main"
                    PiduxRepo.daemonChannel = prefs[KEY_DAEMON_CHANNEL] ?: "releases"
                    PiduxRepo.setMdDefault(prefs[KEY_MD] ?: true)
                    PiduxRepo.setNotifPolicy(PiduxRepo.NotifPolicy(
                        done = prefs[KEY_NOTIF_DONE] ?: true,
                        input = prefs[KEY_NOTIF_INPUT] ?: true,
                        error = prefs[KEY_NOTIF_ERROR] ?: true,
                        urgDone = prefs[KEY_URG_DONE] ?: 1,
                        urgInput = prefs[KEY_URG_INPUT] ?: 2,
                        urgError = prefs[KEY_URG_ERROR] ?: 2,
                    ))
                    PiduxRepo.setChatPalette(PiduxRepo.ChatPalette(
                        userBubble = prefs[KEY_COL_USER_BUBBLE],
                        userLink = prefs[KEY_COL_USER_LINK],
                        asstBubble = prefs[KEY_COL_ASST_BUBBLE],
                        asstLink = prefs[KEY_COL_ASST_LINK],
                        background = prefs[KEY_COL_CHAT_BG],
                    ))
                    // (TTS config hydrates in PiduxRepo.attach — it is a
                    // single JSON blob now, and the heavy parts live on
                    // the daemon; only the per-device switches ride here.)
                    configured = servers.any { it.usable }
                    startAt = intent?.getStringExtra("open_session")
                    if (configured == true) startService(Intent(this@MainActivity, PiduxService::class.java))
                }

                LaunchedEffect(configured) {
                    if (configured == true) PiduxRepo.checkForUpdate()
                }

                val notifPermission = rememberLauncherForActivityResult(
                    ActivityResultContracts.RequestPermission()
                ) { }
                LaunchedEffect(Unit) {
                    if (Build.VERSION.SDK_INT >= 33) notifPermission.launch(Manifest.permission.POST_NOTIFICATIONS)
                }

                when (configured) {
                    null -> Unit // splash gap
                    false -> SettingsScreen(onSave = { servers ->
                        scope.launch {
                            persistServers(this@MainActivity, servers)
                            PiduxRepo.configure(servers)
                            PiduxRepo.start()
                            configured = servers.any { it.usable }
                            if (configured == true) startService(Intent(this@MainActivity, PiduxService::class.java))
                        }
                    })
                    else -> {
                        val nav = rememberNavController()
                        // iPad/Google Messages-style two-pane on wide
                        // screens: persistent session rail + chat detail.
                        // Phone keeps the stacked NavHost below.
                        val wide = LocalConfiguration.current.screenWidthDp >= 760
                        var detail by remember { mutableStateOf<Pair<String, String>?>(null) }
                        var overlay by remember { mutableStateOf<String?>(null) }
                        var editorTarget by remember { mutableStateOf<Triple<String, String, String>?>(null) }
                        // Voice calls (CallScreen). Phones push a route,
                        // tablets swap the detail pane — same state either
                        // way. Triple = (serverId, sessionId?, cwd?); a
                        // null sessionId creates a hosted session at cwd,
                        // null cwd means "ask for a folder first".
                        var callT by remember { mutableStateOf<Triple<String, String?, String?>?>(null) }
                        var callFolderPick by remember { mutableStateOf<String?>(null) }
                        LaunchedEffect(startAt) {
                            startAt?.let {
                                // Notification route: dedicated open_server extra + bare session id.
                                // Legacy fallback: "serverId/sessionId" where serverId may itself
                                // contain slashes (it is usually the base URL) — split on the LAST slash.
                                val (sid, id) = when {
                                    intent?.hasExtra("open_server") == true ->
                                        intent.getStringExtra("open_server") to it
                                    it.contains('/') ->
                                        it.substringBeforeLast('/') to it.substringAfterLast('/')
                                    else ->
                                        (PiduxRepo.serverConfigs.value.firstOrNull()?.id ?: "") to it
                                }
                                if (wide) detail = (sid ?: "") to id
                                else nav.navigate("chat/${Uri.encode(sid ?: "")}/${Uri.encode(id)}")
                                startAt = null
                            }
                        }
                        if (wide) {
                            val launchCall: (String, String?, String?) -> Unit = { sv, sess, dir ->
                                when {
                                    sess == null && dir == null -> callFolderPick = sv
                                    sess == null && dir != null -> callT = Triple(sv, null, dir)
                                    else -> callT = Triple(sv, sess, null)
                                }
                            }
                            LaunchedEffect(actionAt) {
                                actionAt?.let { a ->
                                    if (a == "call") {
                                        val t = PiduxRepo.qaCall
                                        val fixed = qaSession(t)
                                        when {
                                            fixed != null -> launchCall(fixed.first, fixed.second, null)
                                            t.isNotBlank() && t != "auto" -> launchCall(t, null, "/root")
                                            else -> preferredCallServer()?.let { launchCall(it, null, "/root") }
                                        }
                                    } else if (a == "prompt") {
                                        val t = PiduxRepo.qaPrompt
                                        val fixed = qaSession(t)
                                        when {
                                            t == "new" -> overlay = "new"
                                            fixed != null -> detail = fixed
                                            else -> PiduxRepo.sessions.value.firstOrNull()
                                                ?.let { detail = it.serverId to it.id }
                                        }
                                    }
                                    actionAt = null
                                }
                            }
                            Box(Modifier.fillMaxSize()) {
                                Row(Modifier.fillMaxSize()) {
                                    Surface(
                                        Modifier.width(360.dp).fillMaxHeight(),
                                        color = MaterialTheme.colorScheme.surfaceVariant,
                                    ) {
                                        SessionListScreen(
                                            onOpen = { sid, id -> detail = sid to id },
                                            onNew = { overlay = "new" },
                                            onSettings = { overlay = "settings" },
                                            activeId = detail?.second,
                                            onCall = launchCall,
                                        )
                                    }
                                    Box(Modifier.fillMaxHeight().weight(1f)) {
                                        val d = detail
                                        if (d == null) {
                                            Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                                                Column(horizontalAlignment = Alignment.CenterHorizontally) {
                                                    Text("pidux",
                                                         style = MaterialTheme.typography.headlineSmall,
                                                         color = MaterialTheme.colorScheme.onSurfaceVariant)
                                                    Spacer(Modifier.height(6.dp))
                                                    Text("Choose a session to start steering",
                                                         style = MaterialTheme.typography.bodyMedium,
                                                         color = MaterialTheme.colorScheme.onSurfaceVariant)
                                                }
                                            }
                                        } else if (callT != null) {
                                            // a live call takes the detail pane
                                            val (cs, cse, cd) = callT!!
                                            key(cse ?: cd) {
                                                dev.pidux.ui.CallScreen(
                                                    serverId = cs,
                                                    sessionId = cse,
                                                    cwd = cd,
                                                    onBack = { callT = null },
                                                    onOpenChat = { sid ->
                                                        callT = null
                                                        detail = cs to sid
                                                    },
                                                )
                                            }
                                        } else if (overlay == "editor" && editorTarget != null) {
                                            // REPLACE the chat pane — as a sibling overlay the
                                            // ChatScreen stayed composed and its 3.5s poll kept
                                            // hammering /session + /messages (and recomposing
                                            // behind the WebView), which made the editor's
                                            // typing feel like mud. Composed-away chat =
                                            // its loops die on their own.
                                            val (esrv, esid, epath) = editorTarget!!
                                            EditorScreen(
                                                api = PiduxRepo.apiFor(esrv),
                                                sid = esid,
                                                initialPath = epath,
                                                onBack = { editorTarget = null },
                                            )
                                        } else {
                                            // key() so switching sessions resets ChatScreen state
                                            key(d.second) {
                                                ChatScreen(serverId = d.first, sessionId = d.second,
                                                           onBack = { detail = null },
                                                           onCall = { callT = Triple(d.first, d.second, null) },
                                                           onOpenFile = { path ->
                                                               // both halves matter on the two-pane
                                                               // layout: target selects the file, the
                                                               // overlay branch actually shows the page
                                                               editorTarget = Triple(d.first, d.second, path)
                                                               overlay = "editor"
                                                           })
                                            }
                                        }
                                    }
                                }
                                when (overlay) {
                                    "settings" -> SettingsScreen(
                                        onSave = { servers ->
                                            scope.launch {
                                                persistServers(this@MainActivity, servers)
                                                PiduxRepo.configure(servers)
                                            }
                                        },
                                        onBack = { overlay = null },
                                        onDisplay = { overlay = "display" },
                                        onVoice = { overlay = "voice" },
                                        onSubagents = { overlay = "subagents" },
                                    )
                                    "display" -> DisplayScreen(onBack = { overlay = "settings" })
                                    "voice" -> VoiceScreen(onBack = { overlay = "settings" })
                                    "subagents" -> SubagentsScreen(onBack = { overlay = "settings" })
                                    "new" -> NewSessionScreen(
                                        onBack = { overlay = null },
                                        onCreated = { sid, id -> detail = sid to id; overlay = null },
                                    )
                                }
                                androidx.activity.compose.BackHandler(
                                    enabled = overlay != null || detail != null,
                                ) { if (overlay != null) overlay = null else detail = null }
                            }
                        } else {
                        val launchCall: (String, String?, String?) -> Unit = { sv, sess, dir ->
                            when {
                                sess == null && dir == null -> callFolderPick = sv
                                else -> nav.navigate(
                                    "call/${Uri.encode(sv)}?sessionId=${sess ?: ""}" +
                                        "&cwd=${Uri.encode(dir ?: "")}")
                            }
                        }
                        LaunchedEffect(actionAt) {
                            actionAt?.let { a ->
                                if (a == "call") {
                                    val t = PiduxRepo.qaCall
                                    val fixed = qaSession(t)
                                    when {
                                        fixed != null -> launchCall(fixed.first, fixed.second, null)
                                        t.isNotBlank() && t != "auto" -> launchCall(t, null, "/root")
                                        else -> preferredCallServer()?.let { launchCall(it, null, "/root") }
                                    }
                                } else if (a == "prompt") {
                                    val t = PiduxRepo.qaPrompt
                                    val fixed = qaSession(t)
                                    when {
                                        t == "new" -> nav.navigate("new")
                                        fixed != null -> nav.navigate(
                                            "chat/${Uri.encode(fixed.first)}/${Uri.encode(fixed.second)}")
                                        else -> {
                                            val s = PiduxRepo.sessions.value.firstOrNull()
                                            if (s != null) nav.navigate(
                                                "chat/${Uri.encode(s.serverId)}/${Uri.encode(s.id)}")
                                            else nav.navigate("new")
                                        }
                                    }
                                }
                                actionAt = null
                            }
                        }
                        NavHost(nav, startDestination = "list") {
                            composable("list") {
                                SessionListScreen(
                                    onOpen = { sid, id -> nav.navigate("chat/${Uri.encode(sid)}/${Uri.encode(id)}") },
                                    onNew = { nav.navigate("new") },
                                    onSettings = { nav.navigate("settings") },
                                    onCall = launchCall,
                                )
                            }
                            composable("chat/{sid}/{id}") { entry ->
                                val csid = entry.arguments?.getString("sid")?.let { Uri.decode(it) } ?: ""
                                ChatScreen(
                                    serverId = csid,
                                    sessionId = entry.arguments?.getString("id") ?: "",
                                    onBack = { nav.popBackStack() },
                                    onCall = {
                                        nav.navigate("call/${Uri.encode(csid)}?sessionId=" +
                                            (entry.arguments?.getString("id") ?: "") + "&cwd=")
                                    },
                                    onOpenFile = { path ->
                                        // sid is a full URL — must be re-encoded
                                        // into the route (a raw "https://…" makes
                                        // the route unmatchable and crashes nav).
                                        nav.navigate(
                                            "editor/" + Uri.encode(entry.arguments?.getString("sid") ?: "") + "/" +
                                                (entry.arguments?.getString("id") ?: "") + "/" + Uri.encode(path),
                                        )
                                    },
                                )
                            }
                            composable("new") {
                                NewSessionScreen(
                                    onBack = { nav.popBackStack() },
                                    onCreated = { sid, id ->
                                        nav.popBackStack()
                                        nav.navigate("chat/${Uri.encode(sid)}/${Uri.encode(id)}")
                                    },
                                )
                            }
                            composable("settings") {
                                SettingsScreen(onSave = { servers ->
                                    scope.launch {
                                        persistServers(this@MainActivity, servers)
                                        PiduxRepo.configure(servers)
                                    }
                                }, onBack = { nav.popBackStack() },
                                   onDisplay = { nav.navigate("display") },
                                   onVoice = { nav.navigate("voice") },
                                   onSubagents = { nav.navigate("subagents") })
                            }
                            composable("display") {
                                DisplayScreen(onBack = { nav.popBackStack() })
                            }
                            composable("voice") {
                                VoiceScreen(onBack = { nav.popBackStack() })
                            }
                            composable("subagents") {
                                SubagentsScreen(onBack = { nav.popBackStack() })
                            }
                            composable(
                                "call/{sid}?sessionId={sessionId}&cwd={cwd}",
                                arguments = listOf(
                                    navArgument("sessionId") { defaultValue = "" },
                                    navArgument("cwd") { defaultValue = "" },
                                ),
                            ) { entry ->
                                val csid = entry.arguments?.getString("sid")?.let { Uri.decode(it) } ?: ""
                                dev.pidux.ui.CallScreen(
                                    serverId = csid,
                                    sessionId = entry.arguments?.getString("sessionId")?.ifBlank { null },
                                    cwd = entry.arguments?.getString("cwd")
                                        ?.let { Uri.decode(it) }?.ifBlank { null },
                                    onBack = { nav.popBackStack() },
                                    onOpenChat = { id ->
                                        // swap this route for the chat so the
                                        // recap message lands on screen
                                        nav.popBackStack()
                                        nav.navigate("chat/${Uri.encode(csid)}/${Uri.encode(id)}")
                                    },
                                )
                            }
                            composable("editor/{sid}/{id}/{path}") { entry ->
                                EditorScreen(
                                    api = PiduxRepo.apiFor(
                                        entry.arguments?.getString("sid")?.let { Uri.decode(it) } ?: ""),
                                    sid = entry.arguments?.getString("id") ?: "",
                                    initialPath = entry.arguments?.getString("path")?.let { Uri.decode(it) } ?: "",
                                    onBack = { nav.popBackStack() },
                                )
                            }
                        }
                        }
                        // "Call agent in a folder…" lands here: browse the
                        // server's filesystem, then the call opens a hosted
                        // session rooted at the chosen directory.
                        callFolderPick?.let { fsrv ->
                            dev.pidux.ui.FolderPickerDialog(
                                api = runCatching { PiduxRepo.apiFor(fsrv) }.getOrNull(),
                                onDismiss = { callFolderPick = null },
                                onPick = { dir ->
                                    callFolderPick = null
                                    if (wide) callT = Triple(fsrv, null, dir)
                                    else nav.navigate(
                                        "call/${Uri.encode(fsrv)}?sessionId=&cwd=${Uri.encode(dir)}")
                                },
                            )
                        }
                    }
                }
            }
        }
    }
}
