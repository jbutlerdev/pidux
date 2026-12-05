package dev.pidux

import android.Manifest
import android.content.Intent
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
import dev.pidux.ui.ChatScreen
import dev.pidux.ui.NewSessionScreen
import dev.pidux.ui.SessionListScreen
import dev.pidux.ui.SettingsScreen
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

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            PiduxTheme {
                val scope = rememberCoroutineScope()
                var configured by remember { mutableStateOf<Boolean?>(null) }
                var startAt by remember { mutableStateOf<String?>(null) }

                LaunchedEffect(Unit) {
                    val prefs = dataStore.data.first()
                    val server = prefs[KEY_SERVER] ?: ""
                    val token = prefs[KEY_TOKEN] ?: ""
                    PiduxRepo.configure(server, token)
                    PiduxRepo.updateChannel = prefs[KEY_CHANNEL] ?: "releases"
                    PiduxRepo.setMdDefault(prefs[KEY_MD] ?: true)
                    configured = server.isNotBlank() && token.isNotBlank()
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
                    false -> SettingsScreen(onSave = { server, token ->
                        scope.launch {
                            dataStore.edit {
                                it[KEY_SERVER] = server
                                it[KEY_TOKEN] = token
                            }
                            PiduxRepo.configure(server, token)
                            configured = true
                            startService(Intent(this@MainActivity, PiduxService::class.java))
                        }
                    })
                    else -> {
                        val nav = rememberNavController()
                        LaunchedEffect(startAt) {
                            startAt?.let {
                                nav.navigate("chat/$it")
                                startAt = null
                            }
                        }
                        NavHost(nav, startDestination = "list") {
                            composable("list") {
                                SessionListScreen(
                                    onOpen = { nav.navigate("chat/$it") },
                                    onNew = { nav.navigate("new") },
                                    onSettings = { nav.navigate("settings") },
                                )
                            }
                            composable("chat/{id}") { entry ->
                                ChatScreen(
                                    sessionId = entry.arguments?.getString("id") ?: "",
                                    onBack = { nav.popBackStack() },
                                )
                            }
                            composable("new") {
                                NewSessionScreen(
                                    onBack = { nav.popBackStack() },
                                    onCreated = { id ->
                                        nav.popBackStack()
                                        nav.navigate("chat/$id")
                                    },
                                )
                            }
                            composable("settings") {
                                SettingsScreen(onSave = { server, token ->
                                    scope.launch {
                                        dataStore.edit {
                                            it[KEY_SERVER] = server
                                            it[KEY_TOKEN] = token
                                        }
                                        PiduxRepo.configure(server, token)
                                        PiduxRepo.stop()
                                        PiduxRepo.start()
                                        nav.popBackStack()
                                    }
                                }, onBack = { nav.popBackStack() })
                            }
                        }
                    }
                }
            }
        }
    }
}
