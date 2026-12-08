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
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.*
import androidx.compose.ui.graphics.Color
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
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
        requestDozeExemptionOnce()
        enableEdgeToEdge()
        setContent {
            PiduxTheme {
                val scope = rememberCoroutineScope()
                var configured by remember { mutableStateOf<Boolean?>(null) }
                var startAt by remember { mutableStateOf<String?>(null) }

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
                    PiduxRepo.updateChannel = prefs[KEY_CHANNEL] ?: "releases"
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
                                nav.navigate("chat/${Uri.encode(sid ?: "")}/${Uri.encode(id)}")
                                startAt = null
                            }
                        }
                        NavHost(nav, startDestination = "list") {
                            composable("list") {
                                SessionListScreen(
                                    onOpen = { sid, id -> nav.navigate("chat/${Uri.encode(sid)}/${Uri.encode(id)}") },
                                    onNew = { nav.navigate("new") },
                                    onSettings = { nav.navigate("settings") },
                                )
                            }
                            composable("chat/{sid}/{id}") { entry ->
                                ChatScreen(
                                    serverId = entry.arguments?.getString("sid")?.let { Uri.decode(it) } ?: "",
                                    sessionId = entry.arguments?.getString("id") ?: "",
                                    onBack = { nav.popBackStack() },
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
                                   onDisplay = { nav.navigate("display") })
                            }
                            composable("display") {
                                DisplayScreen(onBack = { nav.popBackStack() })
                            }
                        }
                    }
                }
            }
        }
    }
}
