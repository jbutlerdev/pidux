package dev.pidux.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.CreateNewFolder
import androidx.compose.material.icons.filled.Folder
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import dev.pidux.api.PiduxApi
import dev.pidux.repo.PiduxRepo
import kotlinx.coroutines.launch

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun NewSessionScreen(onBack: () -> Unit, onCreated: (serverId: String, id: String) -> Unit) {
    val scope = rememberCoroutineScope()
    val configs by PiduxRepo.serverConfigs.collectAsState()
    val active = configs.filter { it.usable }
    var sid by remember { mutableStateOf(active.firstOrNull()?.id ?: "") }
    val api = PiduxRepo.apiFor(sid)

    var cwd by remember { mutableStateOf(System.getProperty("user.home") ?: "") }
    var newDir by remember { mutableStateOf("") }
    var name by remember { mutableStateOf("") }
    var model by remember { mutableStateOf("") }
    var prompt by remember { mutableStateOf("") }
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }
    var browse by remember { mutableStateOf(false) }

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text("New pi session") },
                navigationIcon = {
                    IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back") }
                }
            )
        }
    ) { pad ->
        Column(
            // Scrollable with imePadding AFTER the scroll modifier: with the
            // keyboard up (name / first prompt are the fields everyone uses
            // first) the unscrollable column left the prompt box and the
            // Start button stranded behind the keyboard on phones.
            Modifier.fillMaxSize().padding(pad).padding(16.dp)
                .verticalScroll(rememberScrollState()).imePadding(),
            verticalArrangement = Arrangement.spacedBy(12.dp)
        ) {
            if (active.size > 1) {
                Text("Server", style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
                Row(
                    Modifier.horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    active.forEach { c ->
                        FilterChip(
                            selected = sid == c.id,
                            onClick = { sid = c.id },
                            label = { Text(c.shortName) },
                        )
                    }
                }
            }
            OutlinedTextField(
                value = cwd, onValueChange = { cwd = it },
                label = { Text("Directory") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
                trailingIcon = {
                    IconButton(onClick = { browse = true }) { Icon(Icons.Filled.Folder, "Browse") }
                }
            )
            OutlinedTextField(
                value = newDir, onValueChange = { newDir = it },
                label = { Text("New subdirectory (optional — created first)") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
                leadingIcon = { Icon(Icons.Filled.CreateNewFolder, null) }
            )
            OutlinedTextField(
                value = name, onValueChange = { name = it },
                label = { Text("Session name (optional)") },
                singleLine = true, modifier = Modifier.fillMaxWidth(),
                keyboardOptions = androidx.compose.foundation.text.KeyboardOptions(
                    imeAction = androidx.compose.ui.text.input.ImeAction.Next
                )
            )
            OutlinedTextField(
                value = model, onValueChange = { model = it },
                label = { Text("Model (optional: provider/model)") },
                singleLine = true, modifier = Modifier.fillMaxWidth(),
                keyboardOptions = androidx.compose.foundation.text.KeyboardOptions(
                    imeAction = androidx.compose.ui.text.input.ImeAction.Next
                )
            )
            OutlinedTextField(
                value = prompt, onValueChange = { prompt = it },
                label = { Text("First prompt (optional)") },
                modifier = Modifier.fillMaxWidth().heightIn(min = 80.dp, max = 200.dp),
                maxLines = 8
            )
            error?.let { Text(it, color = MaterialTheme.colorScheme.error) }
            Button(
                onClick = {
                    busy = true; error = null
                    scope.launch {
                        try {
                            var dir = cwd.trim()
                            val nd = newDir.trim()
                            if (nd.isNotEmpty()) {
                                dir = api.mkdir(dir.trimEnd('/') + "/" + nd)
                            }
                            require(dir.isNotBlank()) { "directory is required" }
                            val s = api.createSession(
                                dir,
                                name.trim().ifBlank { null },
                                model.trim().ifBlank { null },
                                prompt.trim().ifBlank { null },
                            )
                            onCreated(sid, s.id)
                        } catch (e: Exception) {
                            error = e.message ?: "create failed"
                            busy = false
                        }
                    }
                },
                enabled = !busy,
                modifier = Modifier.fillMaxWidth().height(48.dp),
            ) {
                if (busy) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
                else Text("Start session")
            }
        }
    }

    if (browse) {
        DirPickerDialog(
            api = api,
            onDismiss = { browse = false },
            onPick = { dir -> cwd = dir; browse = false },
        )
    }
}

@Composable
private fun DirPickerDialog(api: dev.pidux.api.PiduxApi, onDismiss: () -> Unit, onPick: (String) -> Unit) {
    val scope = rememberCoroutineScope()
    val stack = remember { mutableStateListOf(System.getProperty("user.home") ?: "/") }
    var dirs by remember { mutableStateOf<List<dev.pidux.api.DirEntry>>(emptyList()) }
    var loading by remember { mutableStateOf(true) }

    fun load(path: String) {
        loading = true
        scope.launch {
            try {
                val r = api.listDirs(path)
                dirs = r.dirs
            } catch (_: Exception) {
                dirs = emptyList()
            }
            loading = false
        }
    }
    LaunchedEffect(stack.last()) { load(stack.last()) }

    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Choose directory") },
        text = {
            Column(Modifier.fillMaxWidth()) {
                Text(
                    stack.last(),
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.primary,
                    maxLines = 1,
                )
                Spacer(Modifier.height(8.dp))
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    TextButton(onClick = { if (stack.size > 1) stack.removeAt(stack.lastIndex) }) { Text("Up") }
                    TextButton(onClick = { onPick(stack.last()) }) { Text("Select here") }
                }
                HorizontalDivider(Modifier.padding(vertical = 4.dp))
                if (loading) {
                    Box(Modifier.fillMaxWidth().height(200.dp), contentAlignment = Alignment.Center) {
                        CircularProgressIndicator()
                    }
                } else {
                    LazyColumn(Modifier.height(300.dp)) {
                        items(dirs) { d ->
                            Row(
                                Modifier.fillMaxWidth().clickable { stack.add(d.path) }
                                    .padding(vertical = 10.dp),
                                verticalAlignment = Alignment.CenterVertically
                            ) {
                                Icon(Icons.Filled.Folder, null,
                                    tint = MaterialTheme.colorScheme.primary)
                                Spacer(Modifier.width(10.dp))
                                Text(d.name, maxLines = 1)
                            }
                        }
                    }
                }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}
