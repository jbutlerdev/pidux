package dev.pidux.ui

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

private val json = Json { ignoreUnknownKeys = true }

fun JsonElement?.obj(): JsonObject? = this as? JsonObject

/** Extract role from a raw session entry element. */
fun roleOf(entry: JsonElement?): String =
    entry.obj()?.get("message")?.obj()?.get("role")?.jsonPrimitive?.contentOrNull ?: ""

/** Extract plain text from a raw session entry element. */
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
fun toolNameOf(entry: JsonElement?): String =
    entry.obj()?.get("message")?.obj()?.get("toolName")?.jsonPrimitive?.contentOrNull ?: ""
