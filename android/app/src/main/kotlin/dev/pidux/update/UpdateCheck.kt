package dev.pidux.update

import android.content.Context
import android.net.Uri
import dev.pidux.BuildConfig
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.OkHttpClient
import okhttp3.Request
import java.util.concurrent.TimeUnit

data class UpdateInfo(
    val available: Boolean,
    val channel: String,
    val label: String,      // e.g. "v1.4.0" or "main @ 1a2b3c4"
    val url: Uri,
)

object UpdateCheck {

    const val CHANNEL_RELEASES = "releases"
    const val CHANNEL_MAIN = "main"

    private val json = Json { ignoreUnknownKeys = true }
    private val http by lazy {
        OkHttpClient.Builder().connectTimeout(10, TimeUnit.SECONDS)
            .callTimeout(20, TimeUnit.SECONDS).build()
    }

    suspend fun check(channel: String): UpdateInfo = withContext(Dispatchers.IO) {
        try {
            if (channel == CHANNEL_MAIN) checkMain() else checkReleases()
        } catch (e: Exception) {
            UpdateInfo(false, channel, "check failed: ${e.message ?: "network"}", Uri.EMPTY)
        }
    }

    private fun getEl(url: String): kotlinx.serialization.json.JsonElement {
        val req = Request.Builder().url(url)
            .header("Accept", "application/vnd.github+json")
            .header("User-Agent", "pidux-android")
            .build()
        http.newCall(req).execute().use { resp ->
            val body = resp.body?.string() ?: error("empty")
            if (!resp.isSuccessful) error("github ${resp.code}")
            return json.parseToJsonElement(body)
        }
    }

    private fun get(url: String): JsonObject = getEl(url).jsonObject

    private fun checkReleases(): UpdateInfo {
        val rel = get("https://api.github.com/repos/${BuildConfig.GH_REPO}/releases/latest")
        val tag = rel["tag_name"]?.jsonPrimitive?.contentOrNull ?: "unknown"
        var url = rel["html_url"]?.jsonPrimitive?.contentOrNull ?: "https://github.com/${BuildConfig.GH_REPO}/releases"
        // prefer a direct apk asset when present
        runCatching {
            rel["assets"]?.jsonArray?.mapNotNull {
                it.jsonObject["browser_download_url"]?.jsonPrimitive?.contentOrNull
            }?.firstOrNull { it.endsWith(".apk", true) }?.let { url = it }
        }
        val newer = isNewer(tag, BuildConfig.VERSION_NAME)
        return UpdateInfo(newer, CHANNEL_RELEASES, tag, Uri.parse(url))
    }

    private fun checkMain(): UpdateInfo {
        // CI publishes a rolling prerelease tagged "main" with the debug APK;
        // its body carries the commit sha the APK was built from.
        runCatching {
            val rel = get("https://api.github.com/repos/${BuildConfig.GH_REPO}/releases/tags/main")
            val body = rel["body"]?.jsonPrimitive?.contentOrNull ?: ""
            val builtSha = Regex("[0-9a-f]{40}").find(body)?.value ?: ""
            var url = rel["html_url"]?.jsonPrimitive?.contentOrNull
                ?: "https://github.com/${BuildConfig.GH_REPO}/releases/tag/main"
            val apk = runCatching {
                val urls = rel["assets"]?.jsonArray?.mapNotNull {
                    it.jsonObject["browser_download_url"]?.jsonPrimitive?.contentOrNull
                }.orEmpty()
                // GitHub returns assets in upload order, which historically
                // put the 20 MB unshrunk debug build first; the phone should
                // always take the 3 MB R8 release.
                urls.firstOrNull { it.endsWith("app-release.apk", true) }
                    ?: urls.firstOrNull { it.endsWith(".apk", true) }
            }.getOrNull()
            if (apk != null) url = apk
            val newer = builtSha.isNotEmpty() && BuildConfig.GIT_HASH != "unknown" &&
                !builtSha.startsWith(BuildConfig.GIT_HASH)
            return UpdateInfo(newer, CHANNEL_MAIN, "main @ ${builtSha.take(7)}", Uri.parse(url))
        }
        // fallback: compare against the head commit of main
        val commits = getEl("https://api.github.com/repos/${BuildConfig.GH_REPO}/commits?sha=main&per_page=1").jsonArray
        val first = commits.firstOrNull()?.jsonObject
        val sha = first?.get("sha")?.jsonPrimitive?.contentOrNull ?: ""
        val html = first?.get("html_url")?.jsonPrimitive?.contentOrNull
            ?: "https://github.com/${BuildConfig.GH_REPO}/commits/main"
        val newer = sha.isNotEmpty() && !sha.startsWith(BuildConfig.GIT_HASH) &&
            BuildConfig.GIT_HASH != "unknown"
        return UpdateInfo(newer, CHANNEL_MAIN, "main @ ${sha.take(7)}", Uri.parse(html))
    }

    /** dotted-version comparison, ignores a leading "v" */
    fun isNewer(candidate: String, current: String): Boolean {
        val a = candidate.trimStart('v', 'V').split('.', '-', '+').map { it.toIntOrNull() ?: 0 }
        val b = current.trimStart('v', 'V').split('.', '-', '+').map { it.toIntOrNull() ?: 0 }
        for (i in 0 until maxOf(a.size, b.size)) {
            val x = a.getOrElse(i) { 0 }
            val y = b.getOrElse(i) { 0 }
            if (x != y) return x > y
        }
        return false
    }
}
