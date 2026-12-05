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

@Serializable
data class ServerEvent(
    val type: String = "",
    @SerialName("session_id") val sessionId: String? = null,
    val data: JsonElement? = null,
    /** which upstream emitted this event (client-side tag) */
    val serverId: String = "",
)
