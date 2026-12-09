package dev.pidux.ui

import android.annotation.SuppressLint
import android.webkit.JavascriptInterface
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.webkit.WebViewAssetLoader
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.clickable
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Description
import androidx.compose.material.icons.filled.Folder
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
                    var w = web
                    // WebView may not be composed yet, and even composed,
                    // Monaco's AMD require() boots asynchronously; retry
                    // until the model actually lands (~2s budget).
                    var loaded = false
                    // Stable per (path, content): the page short-circuits
                    // repeat pushes, so retry storms can't re-focus the
                    // editor and yank the keyboard back after you dismiss it.
                    val nonce = "$p:$${f.content.hashCode()}"
                    for (i in 0 until 50) {
                        w = web
                        if (w != null && pageReady) {
                            loaded = push(w, f.content, p, nonce)
                            if (loaded) break
                        }
                        kotlinx.coroutines.delay(40)
                    }
                    if (!loaded) android.util.Log.w("PiduxEditor", "buffer never landed")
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
                Phase.Pick -> FilePicker(
                    api = api, sid = sid,
                    onPicked = { p -> path = p; loadFile(p) },
                )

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
                            // Monaco loads its AMD chunks and spawns its
                            // worker from file:// — these three flags are
                            // what make a vendored web editor possible.
                            // Serve assets from a pseudo-HTTPS origin, not
                            // file://. The WebView forbids workers on file://,
                            // which silently demoted Monaco's tokenizer to the
                            // main thread (slow highlighting); on the https
                            // origin the worker is legal and grammars load fast.
                            val assets = WebViewAssetLoader.Builder()
                                .addPathHandler("/assets/", WebViewAssetLoader.AssetsPathHandler(ctx))
                                .build()
                            setBackgroundColor(0xFF101418.toInt())
                            // Order matters: the client and bridge must exist
                            // BEFORE loadUrl — file:// pages can finish during
                            // the call itself, and a late-attached client
                            // never sees onPageFinished (blank editor).
                            addJavascriptInterface(object : Any() {
                                @JavascriptInterface
                                fun onDirty(d: Boolean) { dirty = d }

                                @JavascriptInterface
                                fun requestSave() { doSave() }
                            }, "PiduxHost")
                            webViewClient = object : WebViewClient() {
                                override fun shouldInterceptRequest(
                                    view: WebView, request: android.webkit.WebResourceRequest,
                                ): android.webkit.WebResourceResponse? =
                                    assets.shouldInterceptRequest(request.url)

                                override fun onPageFinished(view: WebView, url: String?) {
                                    pageReady = true
                                }

                                override fun onReceivedError(view: WebView, err: android.webkit.WebResourceRequest, e: android.webkit.WebResourceError) {
                                    android.util.Log.w("PiduxEditor", "load error ${err.url}: ${e.description}")
                                }
                            }
                            // JS console → logcat: blank-editor mysteries die here
                            webChromeClient = object : android.webkit.WebChromeClient() {
                                override fun onConsoleMessage(m: android.webkit.ConsoleMessage): Boolean {
                                    android.util.Log.d("PiduxEditor", "${m.lineNumber()}: ${m.message()}")
                                    return true
                                }
                            }
                            // Compose's AndroidView is not focusable in
                            // touch mode by default: taps would drive the DOM
                            // cursor but never hand the window input
                            // connection to the WebView — so the soft
                            // keyboard refused to raise on tap at all.
                            isFocusableInTouchMode = true
                            web = this
                            // must run after the view is attached — a
                            // factory-time requestFocus() silently fails
                            post { requestFocus() }
                            loadUrl("https://appassets.androidplatform.net/assets/editor/editor.html")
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

/**
 * The file picker: the session's working directory, browsed. The daemon
 * already hides what the editor would refuse (dotfiles, symlinks,
 * oversized, sensitive names), so everything here is openable — except
 * huge directories, which it caps. Typing a path remains as a footer
 * affordance for muscle-memory users and paths that just got created.
 */
@Composable
private fun FilePicker(api: PiduxApi?, sid: String, onPicked: (String) -> Unit) {
    var dir by remember { mutableStateOf("") }
    var entries by remember { mutableStateOf<List<dev.pidux.api.FsEntry>?>(null) }
    var listError by remember { mutableStateOf<String?>(null) }
    var manual by remember { mutableStateOf(false) }
    var pick by remember { mutableStateOf("") }

    LaunchedEffect(dir) {
        listError = null
        entries = null
        try {
            entries = api?.fsList(sid, dir)?.entries
                ?: emptyList<dev.pidux.api.FsEntry>()
        } catch (e: Exception) {
            listError = e.message ?: "listing failed"
        }
    }

    Column(Modifier.fillMaxSize()) {
        Row(
            Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (dir.isNotEmpty()) {
                TextButton(onClick = {
                    dir = dir.substringBeforeLast('/', "")
                }) { Text("↑") }
            }
            Text(
                "this session / " + dir,
                style = MaterialTheme.typography.labelLarge,
                maxLines = 1, overflow = androidx.compose.ui.text.style.TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            TextButton(onClick = { manual = !manual }) {
                Text(if (manual) "Browse" else "Path…")
            }
        }
        HorizontalDivider()
        if (manual) {
            Column(Modifier.padding(12.dp)) {
                OutlinedTextField(
                    value = pick, onValueChange = { pick = it },
                    label = { Text("path relative to the session directory") },
                    singleLine = true, modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(8.dp))
                Button(onClick = { if (pick.isNotBlank()) onPicked(pick.trim()) }) { Text("Open") }
            }
            HorizontalDivider()
        }
        val es = entries
        when {
            listError != null -> Column(Modifier.padding(16.dp)) {
                Text(listError ?: "", color = MaterialTheme.colorScheme.error,
                     style = MaterialTheme.typography.bodySmall)
                Spacer(Modifier.height(8.dp))
                OutlinedButton(onClick = { dir = dir }) { Text("Retry") }
            }
            es == null -> Box(Modifier.fillMaxSize(), Alignment.Center) { CircularProgressIndicator() }
            es.isEmpty() -> Box(Modifier.fillMaxSize().padding(24.dp), Alignment.Center) {
                Text("nothing editable here", style = MaterialTheme.typography.bodyMedium,
                     color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            else -> androidx.compose.foundation.lazy.LazyColumn(Modifier.fillMaxSize()) {
                items(es) { e ->
                    Row(
                        Modifier.fillMaxWidth()
                            .clickable {
                                if (e.dir) dir = if (dir.isEmpty()) e.name else "$dir/${e.name}"
                                else onPicked(if (dir.isEmpty()) e.name else "$dir/${e.name}")
                            }
                            .padding(horizontal = 16.dp, vertical = 12.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Icon(
                            if (e.dir) androidx.compose.material.icons.Icons.Filled.Folder
                            else androidx.compose.material.icons.Icons.Filled.Description,
                            null,
                            tint = if (e.dir) MaterialTheme.colorScheme.primary
                                   else MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.size(18.dp),
                        )
                        Spacer(Modifier.width(12.dp))
                        Text(
                            if (e.dir) e.name + "/" else e.name,
                            style = MaterialTheme.typography.bodyMedium,
                            maxLines = 1, overflow = androidx.compose.ui.text.style.TextOverflow.Ellipsis,
                            modifier = Modifier.weight(1f),
                        )
                        if (!e.dir && e.size > 0) {
                            Text(
                                if (e.size < 1024) "${e.size} B"
                                else "${e.size / 1024} KB",
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
            }
        }
    }
}

/** Hand the buffer to CodeMirror. JSONObject.quote handles every nasty char. */
/** Hand the buffer to Monaco. Returns true once the model actually lands
 *  (load() reports false while require() is still booting). JSONObject.quote
 *  handles every nasty char. */
private suspend fun push(view: WebView, text: String, path: String, nonce: String): Boolean {
    // IIFE + try/catch: a bare top-level call under evaluateJavascript is
    // parsed in global scope, where one SyntaxError once cost an hour; the
    // wrapper keeps failures reportable instead of silently blank.
    val js = "(function(){try{return String(PiduxEditor.ready()&&PiduxEditor.load(" +
        org.json.JSONObject.quote(text) + ", " + org.json.JSONObject.quote(path) + ", " +
        org.json.JSONObject.quote(nonce) +
        "))}catch(e){return 'ERR '+(e&&e.stack?e.stack:e)}})()"
    // suspendCancellableCoroutine, NOT a latch: the evaluateJavascript
    // callback is posted to the main looper, and the load loop runs on
    // main — latch.await starved its own callback, freezing the UI one
    // full second per attempt (the "runs like shit" report). Suspend
    // yields instead; the callback resumes us.
    return suspendCancellableCoroutine { cont ->
        view.evaluateJavascript(js) { r ->
            if (r?.contains("ERR") == true) android.util.Log.e("PiduxEditor", "load failed: " + r)
            cont.resume(r?.contains("true") == true)
        }
    }
}


/** True once editor.html's script block has defined the bridge object. */
private suspend fun bridgeReady(view: WebView): Boolean =
    eval(view, "typeof PiduxEditor") == "object"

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
