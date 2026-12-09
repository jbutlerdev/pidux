package dev.pidux.ui

import android.annotation.SuppressLint
import android.webkit.JavascriptInterface
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import dev.pidux.api.PiduxApi
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlin.coroutines.resume

/**
 * In-app file editor (docs/BACKLOG.md item 5): CodeMirror 5 from assets/
 * inside a WebView, backed by the daemon's session-scoped CAS file API.
 *
 * Buffer truth lives in CodeMirror (one getValue() call away); Kotlin holds
 * only metadata: the ETag hash we last saw, dirtiness, and conflict state.
 * Saves are compare-and-swap: a stale base hash means the agent edited the
 * file underneath us, and the user chooses reload-vs-overwrite rather than
 * being silently clobbered in either direction.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun EditorScreen(api: PiduxApi?, sid: String, initialPath: String, onBack: () -> Unit) {
    var path by remember { mutableStateOf(initialPath) }
    var phase by remember { mutableStateOf(if (initialPath.isBlank()) Phase.Pick else Phase.Loading) }
    var error by remember { mutableStateOf<String?>(null) }
    var dirty by remember { mutableStateOf(false) }
    var saving by remember { mutableStateOf(false) }
    var conflict by remember { mutableStateOf<String?>(null) } // server hash
    var baseHash by remember { mutableStateOf("") }
    var content by remember { mutableStateOf<String?>(null) } // pending handoff to JS
    var pageReady by remember { mutableStateOf(false) }
    var web by remember { mutableStateOf<WebView?>(null) }
    var discardAsk by remember { mutableStateOf(false) }
    val scope = rememberCoroutineScope()

    // Latest closures for the JS bridge (it outlives recompositions).
    val dirtyNow = rememberUpdatedState(dirty)
    val savingNow = rememberUpdatedState(saving)

    fun loadFile(p: String) {
        scope.launch {
            phase = Phase.Loading
            error = null
            try {
                val f = api?.fsRead(sid, p)
                if (f == null) {
                    error = "no server connected"
                    phase = Phase.Error
                } else {
                    baseHash = f.hash
                    content = f.content
                    dirty = false
                    phase = Phase.Ready
                    if (pageReady) web?.let { push(it, f.content, p) }
                }
            } catch (e: Exception) {
                error = e.message ?: "read failed"
                phase = Phase.Error
            }
        }
    }

    fun doSave() {
        if (savingNow.value || !dirtyNow.value) return
        val w = web ?: return
        scope.launch {
            saving = true
            try {
                val text = eval(w, "PiduxEditor.getText()") ?: return@launch
                val conflictHash = api?.fsWrite(sid, path, text, baseHash)
                if (conflictHash != null) {
                    conflict = conflictHash
                } else {
                    baseHash = sha256Hex(text)
                    dirty = false
                }
            } catch (e: Exception) {
                error = e.message ?: "save failed"
            } finally {
                saving = false
            }
        }
    }

    @SuppressLint("SetJavaScriptEnabled")
    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Text(
                        path.ifBlank { "Open file" },
                        style = MaterialTheme.typography.bodyMedium,
                        maxLines = 1,
                    )
                },
                navigationIcon = {
                    IconButton(onClick = { if (dirty) discardAsk = true else onBack() }) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, "Back")
                    }
                },
                actions = {
                    if (saving) LinearProgressIndicator(Modifier.width(56.dp))
                    if (phase == Phase.Ready) {
                        TextButton(onClick = { doSave() }, enabled = dirty) {
                            Text(if (dirty) "Save" else "Saved")
                        }
                    }
                },
            )
        },
    ) { pad ->
        Column(Modifier.padding(pad).fillMaxSize()) {
            when (phase) {
                Phase.Pick -> Column(Modifier.padding(16.dp).verticalScroll(rememberScrollState())) {
                    Text(
                        "Open a file from this session's working directory. Paths are relative; " +
                            "dotfiles and anything outside the session directory is refused.",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                    Spacer(Modifier.height(12.dp))
                    var pick by remember { mutableStateOf("") }
                    OutlinedTextField(
                        value = pick, onValueChange = { pick = it },
                        label = { Text("path — e.g. notes/todo.md") },
                        singleLine = true, modifier = Modifier.fillMaxWidth(),
                    )
                    Spacer(Modifier.height(12.dp))
                    Button(onClick = {
                        if (pick.isNotBlank()) {
                            path = pick.trim()
                            loadFile(path)
                        }
                    }) { Text("Open") }
                }

                Phase.Loading -> Box(Modifier.fillMaxSize(), Alignment.Center) {
                    Column(horizontalAlignment = Alignment.CenterHorizontally) {
                        CircularProgressIndicator()
                        Spacer(Modifier.height(10.dp))
                        Text("loading $path…", style = MaterialTheme.typography.bodySmall)
                    }
                }

                Phase.Error -> Column(Modifier.padding(16.dp)) {
                    Text("Can't open this file", style = MaterialTheme.typography.titleSmall)
                    Spacer(Modifier.height(6.dp))
                    Text(
                        error ?: "unknown error",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                    Spacer(Modifier.height(12.dp))
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        OutlinedButton(onClick = { if (dirty) discardAsk = true else onBack() }) { Text("Back") }
                        Button(onClick = { loadFile(path) }) { Text("Retry") }
                    }
                }

                Phase.Ready -> AndroidView<WebView>(
                    modifier = Modifier.fillMaxSize(),
                    factory = { ctx: android.content.Context ->
                        WebView(ctx).apply {
                            settings.javaScriptEnabled = true
                            settings.builtInZoomControls = false
                            setBackgroundColor(0xFF101418.toInt())
                            webViewClient = object : WebViewClient() {
                                override fun onPageFinished(view: WebView, url: String?) {
                                    pageReady = true
                                    content?.let { push(view, it, path) }
                                }
                            }
                            addJavascriptInterface(object : Any() {
                                @JavascriptInterface
                                fun onDirty(d: Boolean) { dirty = d }

                                @JavascriptInterface
                                fun requestSave() { doSave() }
                            }, "PiduxHost")
                            loadUrl("file:///android_asset/cm/editor.html")
                            web = this
                        }
                    },
                )
            }
        }
    }

    // Conflict: the agent (or another client) changed the file after we
    // opened it. Neither side silently wins.
    conflict?.let { serverHash ->
        AlertDialog(
            onDismissRequest = { conflict = null },
            title = { Text("File changed on the server") },
            text = {
                Text("The agent or another client edited this file since you opened it. " +
                    "Reload and redo your changes, or overwrite their version.")
            },
            confirmButton = {
                TextButton(onClick = {
                    conflict = null
                    scope.launch {
                        val w = web ?: return@launch
                        val text = eval(w, "PiduxEditor.getText()") ?: return@launch
                        saving = true
                        try {
                            // Deliberate clobber: base on the CURRENT server hash.
                            val again = api?.fsWrite(sid, path, text, serverHash)
                            if (again == null) {
                                baseHash = sha256Hex(text)
                                dirty = false
                            } else conflict = again // raced again
                        } finally {
                            saving = false
                        }
                    }
                }) { Text("Overwrite") }
            },
            dismissButton = {
                TextButton(onClick = {
                    conflict = null
                    loadFile(path)
                }) { Text("Reload theirs") }
            },
        )
    }

    if (discardAsk) {
        AlertDialog(
            onDismissRequest = { discardAsk = false },
            title = { Text("Discard changes?") },
            text = { Text("$path has unsaved edits.") },
            confirmButton = { TextButton(onClick = { discardAsk = false; onBack() }) { Text("Discard") } },
            dismissButton = { TextButton(onClick = { discardAsk = false; doSave() }) { Text("Save first") } },
        )
    }
}

private enum class Phase { Pick, Loading, Ready, Error }

/** Hand the buffer to CodeMirror. JSONObject.quote handles every nasty char. */
private fun push(view: WebView, text: String, path: String) {
    view.evaluateJavascript(
        "PiduxEditor.load(${org.json.JSONObject.quote(text)}, ${org.json.JSONObject.quote(path)})",
        null,
    )
}

/** evaluateJavascript returns the value JSON-encoded; unwrap it. */
private suspend fun eval(view: WebView, js: String): String? =
    suspendCancellableCoroutine { cont ->
        view.evaluateJavascript(js) { res ->
            val v = try {
                if (res == null || res == "null") null
                else org.json.JSONObject("{" + "\"v\":" + res + "}").optString("v", null).takeIf { it.isNotEmpty() }
            } catch (e: Exception) {
                null
            }
            cont.resume(v)
        }
    }

private fun sha256Hex(s: String): String =
    java.security.MessageDigest.getInstance("SHA-256")
        .digest(s.toByteArray(Charsets.UTF_8))
        .joinToString("") { "%02x".format(it) }
