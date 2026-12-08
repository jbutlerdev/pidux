package dev.pidux.ui

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonPrimitive

private val json = Json { ignoreUnknownKeys = true }

fun JsonElement?.obj(): JsonObject? = this as? JsonObject

/** Extract role from a raw session entry element. */
fun roleOf(entry: JsonElement?): String =
    entry.obj()?.get("message")?.obj()?.get("role")?.jsonPrimitive?.contentOrNull ?: ""

/** Extract plain text from a raw session entry element (tool calls excluded — see toolCallsOf). */
fun textOf(entry: JsonElement?): String = extractText(entry.obj())

fun extractText(entry: JsonObject?): String {
    val content = entry?.get("message")?.obj()?.get("content") ?: return ""
    return try {
        if (content is JsonArray) {
            content.joinToString("\n") { el ->
                val o = el.obj() ?: return@joinToString ""
                when (o["type"]?.jsonPrimitive?.contentOrNull) {
                    "text" -> o["text"]?.jsonPrimitive?.contentOrNull ?: ""
                    "thinking" -> ""
                    "image" -> "⟨image⟩"
                    else -> ""
                }
            }
        } else content.jsonPrimitive.contentOrNull ?: ""
    } catch (_: Exception) {
        ""
    }
}

data class ToolCall(val name: String, val args: String)

/** Tool calls made by an assistant message. */
fun toolCallsOf(entry: JsonElement?): List<ToolCall> {
    val content = entry.obj()?.get("message")?.obj()?.get("content") ?: return emptyList()
    if (content !is JsonArray) return emptyList()
    val out = mutableListOf<ToolCall>()
    for (el in content) {
        val o = el.obj() ?: continue
        val t = o["type"]?.jsonPrimitive?.contentOrNull
        if (t == "toolCall" || t == "toolUse") {
            val name = o["name"]?.jsonPrimitive?.contentOrNull ?: "?"
            val args = (o["arguments"] ?: o["input"])?.toString() ?: ""
            out.add(ToolCall(name, prettifyArgs(args)))
        }
    }
    return out
}

/** A user-attached image inside a message: either a daemon-provided url
 *  (blob extracted at ingest) or inline base64 (older daemons). */
data class MsgImage(val url: String?, val data: String?, val mime: String)

/** Image blocks of a message, in order. */
fun imagesOf(entry: JsonElement?): List<MsgImage> {
    val content = entry.obj()?.get("message")?.obj()?.get("content") ?: return emptyList()
    if (content !is JsonArray) return emptyList()
    val out = mutableListOf<MsgImage>()
    for (el in content) {
        val o = el.obj() ?: continue
        if (o["type"]?.jsonPrimitive?.contentOrNull != "image") continue
        val url = o["url"]?.jsonPrimitive?.contentOrNull
        val data = o["data"]?.jsonPrimitive?.contentOrNull
        if (url == null && data == null) continue
        out.add(MsgImage(url, data, o["mimeType"]?.jsonPrimitive?.contentOrNull ?: "image/png"))
    }
    return out
}

/** Compact one-line-ish rendering of tool call arguments. */
fun prettifyArgs(argsJson: String): String {
    return try {
        val o = json.parseToJsonElement(argsJson).obj()
        if (o == null) argsJson
        else o.entries.joinToString(" ") { (k, v) ->
            val s = v.jsonPrimitive.contentOrNull
                ?: v.toString()
            "$k=${s.take(240)}"
        }
    } catch (_: Exception) {
        argsJson
    }
}

/** Tool name for toolResult entries. */
fun toolNameOf(entry: JsonElement?): String =
    entry.obj()?.get("message")?.obj()?.get("toolName")?.jsonPrimitive?.contentOrNull ?: ""

/** Whether a toolResult entry is an error. */
fun isErrorOf(entry: JsonElement?): Boolean =
    entry.obj()?.get("message")?.obj()?.get("isError")?.jsonPrimitive?.contentOrNull == "true"

/** Timestamp (ISO) of a raw session entry, or null. */
fun tsOf(entry: JsonElement?): String? =
    entry.obj()?.get("timestamp")?.jsonPrimitive?.contentOrNull

/** Format an ISO timestamp as a short clock time (e.g. 9:41 AM). */
fun fmtClock(iso: String): String = try {
    val instant = java.time.Instant.parse(iso)
    java.time.LocalDateTime.ofInstant(instant, java.time.ZoneId.systemDefault())
        .format(java.time.format.DateTimeFormatter.ofPattern("h:mm a"))
        .lowercase()
} catch (_: Exception) {
    ""
}
