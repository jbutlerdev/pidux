package dev.pidux.ui

import androidx.compose.foundation.layout.*
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import androidx.compose.material.icons.Icons
import dev.pidux.BuildConfig
import dev.pidux.repo.PiduxRepo
import kotlinx.coroutines.launch

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SettingsScreen(
    onSave: (server: String, token: String) -> Unit,
    onBack: (() -> Unit)? = null,
) {
    var server by remember { mutableStateOf(PiduxRepo.api.baseUrl) }
    var token by remember { mutableStateOf(PiduxRepo.api.token) }
    var status by remember { mutableStateOf<String?>(null) }
    var testing by remember { mutableStateOf(false) }
    val scope = rememberCoroutineScope()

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
            Modifier.fillMaxSize().padding(pad).padding(24.dp).imePadding(),
            verticalArrangement = Arrangement.spacedBy(16.dp)
        ) {
            if (onBack == null) {
                Text("Connect to pidux", style = MaterialTheme.typography.headlineSmall)
                Text(
                    "Enter the address of your pidux daemon and its access token " +
                        "(shown by `piduxd token` or in ~/.config/pidux/config.json).",
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant
                )
            }
            OutlinedTextField(
                value = server, onValueChange = { server = it },
                label = { Text("Server (host:port or http://…)") },
                singleLine = true, modifier = Modifier.fillMaxWidth()
            )
            OutlinedTextField(
                value = token, onValueChange = { token = it },
                label = { Text("Token") },
                singleLine = true, modifier = Modifier.fillMaxWidth()
            )
            status?.let {
                Text(it, color = MaterialTheme.colorScheme.primary,
                    style = MaterialTheme.typography.labelMedium)
            }
            Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                OutlinedButton(onClick = {
                    testing = true; status = "testing…"
                    scope.launch {
                        PiduxRepo.api.baseUrl = server
                        PiduxRepo.api.token = token
                        status = if (PiduxRepo.api.health()) "connected ✓" else "unreachable ✗"
                        testing = false
                    }
                }, enabled = !testing) { Text("Test") }
                Button(onClick = { onSave(server.trim(), token.trim()) }) { Text("Save") }
            }

            Spacer(Modifier.height(24.dp))
            HorizontalDivider()
            Spacer(Modifier.height(8.dp))
            Text(
                "pidux v${BuildConfig.VERSION_NAME} (build ${BuildConfig.VERSION_CODE}) · " +
                    "git ${BuildConfig.GIT_HASH} · built ${BuildConfig.BUILD_TIME}",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.outline
            )
            Text(
                "server: ${PiduxRepo.api.baseUrl.ifBlank { "—" }} · " +
                    "ws: ${if (PiduxRepo.connected.value) "connected" else "offline"}",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.outline
            )
        }
    }
}
