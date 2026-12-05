package dev.pidux.ui

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

private val json = Json { ignoreUnknownKeys = true }

/** Extract role from a raw session entry json string. */
fun roleOf(entryJson: String): String = try {
    json.parseToJsonElement(entryJson).jsonObject["message"]?.jsonObject
        ?.get("role")?.jsonPrimitive?.contentOrNull ?: ""
} catch (_: Exception) {
    ""
}

/** Extract plain text from a raw session entry json string. */
fun textOf(entryJson: String): String = try {
    extractText(json.parseToJsonElement(entryJson).jsonObject)
} catch (_: Exception) {
    ""
}

fun extractText(entry: JsonObject?): String {
    val content = entry?.get("message")?.jsonObject?.get("content") ?: return ""
    return try {
        if (content is JsonArray) {
            content.joinToString("\n") { el ->
                val o = el.jsonObject
                when (o["type"]?.jsonPrimitive?.contentOrNull) {
                    "text" -> o["text"]?.jsonPrimitive?.contentOrNull ?: ""
                    "thinking" -> ""
                    "toolCall", "toolUse" -> "⟨tool:${o["name"]?.jsonPrimitive?.contentOrNull ?: "?"}⟩"
                    "image" -> "⟨image⟩"
                    else -> ""
                }
            }
        } else content.jsonPrimitive.contentOrNull ?: ""
    } catch (_: Exception) {
        ""
    }
}

/** Tool name for toolResult entries. */
fun toolNameOf(entryJson: String): String = try {
    json.parseToJsonElement(entryJson).jsonObject["message"]?.jsonObject
        ?.get("toolName")?.jsonPrimitive?.contentOrNull ?: ""
} catch (_: Exception) {
    ""
}
