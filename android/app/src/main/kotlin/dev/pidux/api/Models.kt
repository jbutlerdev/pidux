package dev.pidux.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement

@Serializable
data class Session(
    val id: String,
    val mode: String = "history",
    val name: String? = null,
    val cwd: String = "",
    val status: String = "idle",
    val model: String? = null,
    val provider: String? = null,
    val pid: Int? = null,
    @SerialName("session_file") val sessionFile: String? = null,
    @SerialName("created_at") val createdAt: String = "",
    @SerialName("last_active_at") val lastActiveAt: String = "",
    @SerialName("message_count") val messageCount: Int = 0,
    val archived: Boolean = false,
    /** which upstream daemon this session lives on (client-side tag) */
    val serverId: String = "",
) {
    val title: String get() = name?.takeIf { it.isNotBlank() } ?: id.take(8)
    val live: Boolean get() = status == "running"
}

@Serializable
data class ChatMessage(
    @SerialName("entry_id") val entryId: String = "",
    val role: String = "",
    val text: String = "",
    val entry: JsonElement? = null,
    val ts: String = "",
    val rowid: Long = 0,
)

@Serializable
data class DirsResponse(val path: String = "", val dirs: List<DirEntry> = emptyList())

@Serializable
data class DirEntry(val name: String, val path: String)

/**
 * One slash command available in a session. [source] is what pi reports —
 * "extension" (pi.registerCommand), "prompt" (template .md), "skill"
 * (name prefixed "skill:") — plus "builtin" for the daemon-mapped TUI
 * commands (/compact, /model, /thinking, /clone, /session).
 */
@Serializable
data class SlashCommand(
    val name: String,
    val description: String? = null,
    val source: String = "extension",
    val sourceInfo: CommandSourceInfo? = null,
) {
    val scope: String? get() = sourceInfo?.scope
    val kindLabel: String get() = when (source) {
        "skill" -> "skill"
        "prompt" -> "template"
        "extension" -> "ext"
        "builtin" -> "built-in"
        else -> source
    }
}

@Serializable
data class CommandSourceInfo(
    val path: String? = null,
    val scope: String? = null,   // user | project | temporary
    val origin: String? = null,
)

@Serializable
data class CommandsResponse(val commands: List<SlashCommand> = emptyList())

/**
 * Context-window gauge data, straight from pi: the same estimate pi uses
 * for its TUI footer and compaction decisions. All fields nullable — right
 * after compaction they stay null until the next assistant response.
 */
@Serializable
data class ContextUsage(
    val tokens: Long? = null,
    @SerialName("contextWindow") val contextWindow: Long? = null,
    val percent: Double? = null,
)

/** GET /api/sessions/{id}/stats — hosted sessions also carry session totals. */
@Serializable
data class SessionStats(
    @SerialName("contextUsage") val contextUsage: ContextUsage? = null,
    val tokens: SessionTokens? = null,
    val cost: Double? = null,
)

@Serializable
data class SessionTokens(
    val input: Long = 0,
    val output: Long = 0,
    @SerialName("cacheRead") val cacheRead: Long = 0,
    @SerialName("cacheWrite") val cacheWrite: Long = 0,
    val total: Long = 0,
)

@Serializable
data class ServerEvent(
    val type: String = "",
    @SerialName("session_id") val sessionId: String? = null,
    val data: JsonElement? = null,
    /** which upstream emitted this event (client-side tag) */
    val serverId: String = "",
)
