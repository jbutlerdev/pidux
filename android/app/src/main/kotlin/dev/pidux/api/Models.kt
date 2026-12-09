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

/** Declarative UI tree published by an extension (or the daemon itself,
 * e.g. the cron list) for a session. `tree` is a schema-driven JSON node;
 * see docs/COMPONENTS.md. Unknown node types must degrade to their
 * `text` fallback. */
@Serializable
data class UIComponent(
    val id: String,
    val title: String? = null,
    val tree: JsonElement? = null,
    @SerialName("updated_at") val updatedAt: String = "",
)

@Serializable
data class ComponentsResponse(val components: List<UIComponent> = emptyList())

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

/**
 * A model pi has configured (from get_available_models / ctx.modelRegistry).
 * Costs are USD per million tokens.
 */
@Serializable
data class AiModel(
    val id: String,
    val name: String? = null,
    val provider: String = "",
    val reasoning: Boolean? = null,
    val input: List<String> = emptyList(),
    @SerialName("contextWindow") val contextWindow: Long? = null,
    @SerialName("maxTokens") val maxTokens: Long? = null,
    val cost: ModelCost? = null,
) {
    val full: String get() = if (provider.isBlank()) id else "$provider/$id"
    val label: String get() = name?.takeIf { it.isNotBlank() } ?: id
}

@Serializable
data class ModelCost(
    val input: Double? = null,
    val output: Double? = null,
    val cacheRead: Double? = null,
    val cacheWrite: Double? = null,
)

/**
 * GET /api/sessions/{id}/models. [scoped] is the session's enabled set
 * (mirrors the TUI /model list; empty = everything is usable); [current] is
 * only present for attached sessions (hosted clients read it from the
 * session row, which the daemon keeps in sync).
 */
@Serializable
data class ModelsResponse(
    val models: List<AiModel> = emptyList(),
    val scoped: List<AiModel> = emptyList(),
    val current: AiModel? = null,
    /** minimatch patterns ("provider/modelId" or bare "modelId") from pi's
     *  settings.json enabledModels — hosted sessions scope client-side. */
    @SerialName("scopedPatterns") val scopedPatterns: List<String> = emptyList(),
)

/** GET /api/update/status — the daemon's view of its own freshness. */
@Serializable
data class DaemonUpdateStatus(
    val current: String = "",
    val latest: String = "",
    val available: Boolean = false,
    val url: String = "",
    val supported: Boolean = false,
    val reason: String = "",
    val checkError: String = "",
)

@Serializable
data class ServerEvent(
    val type: String = "",
    @SerialName("session_id") val sessionId: String? = null,
    val data: JsonElement? = null,
    /** which upstream emitted this event (client-side tag) */
    val serverId: String = "",
)

// ── file editing ────────────────────────────────────────────────────────
@Serializable
data class FsFile(
    val path: String,
    val content: String,
    val hash: String,
    val size: Long = 0,
    val mtime: String = "",
    val new: Boolean = false,
)

@Serializable
data class FsWriteReq(val path: String, val content: String, val baseHash: String)

@Serializable
data class ConflictResp(val error: String = "", val hash: String = "", val detail: String = "")

@Serializable
data class FsEntry(val name: String, val size: Long = 0, val dir: Boolean = false)

@Serializable
data class FsListResp(val path: String, val entries: List<FsEntry> = emptyList())
