package dev.pane.app.protocol

import com.google.gson.*
import com.google.gson.stream.JsonReader
import com.google.gson.stream.JsonToken
import org.erdtman.jcs.NumberToJSON
import java.io.StringReader
import java.security.MessageDigest
import java.util.Base64

val deviceIdFormat = Regex("[A-Za-z0-9_-]{1,128}")
val pinFormat = Regex("[0-9a-f]{64}")

fun ByteArray.sha256(): ByteArray = MessageDigest.getInstance("SHA-256").digest(this)
private const val digits = "0123456789abcdef"
fun ByteArray.hex() = buildString(size * 2) {
    for (b in this@hex) {
        append(digits[(b.toInt() and 255) ushr 4])
        append(digits[b.toInt() and 15])
    }
}
fun ByteArray.base64Url(): String = Base64.getUrlEncoder().withoutPadding().encodeToString(this)
fun String.decodeUrl(size: Int? = null): ByteArray = Base64.getUrlDecoder().decode(this).also {
    require(it.isNotEmpty() && (size == null || it.size == size) && it.base64Url() == this)
}

fun JsonObject.string(field: String): String {
    val value = get(field)
    require(value is JsonPrimitive && value.isString)
    return value.asString
}

fun JsonObject.exactly(vararg fields: String) = require(keySet() == fields.toSet())

/** Decode before materializing an object tree so duplicate names cannot silently overwrite. */
object Wire {
    fun parse(bytes: ByteArray): JsonElement {
        try {
            val text = bytes.decodeToString(throwOnInvalidSequence = true)
            require(!text.startsWith('\uFEFF'))
            val reader = JsonReader(StringReader(text)).apply { strictness = Strictness.STRICT }
            return reader.use {
                val value = read(it, 0)
                require(it.peek() == JsonToken.END_DOCUMENT)
                value
            }
        } catch (_: Exception) {
            throw IllegalArgumentException("Invalid JSON")
        }
    }

    private fun read(input: JsonReader, depth: Int): JsonElement {
        require(depth <= 64)
        return when (input.peek()) {
            JsonToken.BEGIN_OBJECT -> JsonObject().apply {
                input.beginObject()
                while (input.hasNext()) {
                    val name = unicode(input.nextName())
                    require(!has(name))
                    add(name, read(input, depth + 1))
                }
                input.endObject()
            }
            JsonToken.BEGIN_ARRAY -> JsonArray().apply {
                input.beginArray()
                while (input.hasNext()) add(read(input, depth + 1))
                input.endArray()
            }
            JsonToken.STRING -> JsonPrimitive(unicode(input.nextString()))
            JsonToken.NUMBER -> JsonPrimitive(input.nextString().toBigDecimal().also { require(it.toDouble().isFinite()) })
            JsonToken.BOOLEAN -> JsonPrimitive(input.nextBoolean())
            JsonToken.NULL -> JsonNull.INSTANCE.also { input.nextNull() }
            else -> error("Invalid token")
        }
    }

    private fun unicode(value: String): String {
        var i = 0
        while (i < value.length) {
            val ch = value[i++]
            if (ch.isSurrogate()) require(ch.isHighSurrogate() && i < value.length && value[i++].isLowSurrogate())
        }
        return value
    }

    fun canonical(bytes: ByteArray) = canonical(parse(bytes))
    fun canonical(value: JsonElement): ByteArray = buildString { emit(value) }.encodeToByteArray()

    // RFC 8785 sorts raw UTF-16 property names and uses ECMAScript binary64 formatting.
    private fun StringBuilder.emit(value: JsonElement) {
        when (value) {
            is JsonObject -> {
                append('{')
                value.keySet().sorted().forEachIndexed { i, name ->
                    if (i != 0) append(',')
                    quoted(name)
                    append(':')
                    emit(value[name])
                }
                append('}')
            }
            is JsonArray -> {
                append('[')
                value.forEachIndexed { i, element ->
                    if (i != 0) append(',')
                    emit(element)
                }
                append(']')
            }
            is JsonPrimitive -> when {
                value.isString -> quoted(value.asString)
                value.isBoolean -> append(value.asBoolean)
                else -> append(NumberToJSON.serializeNumber(value.asDouble.also { require(it.isFinite()) }))
            }
            is JsonNull -> append("null")
            else -> error("Unsupported JSON")
        }
    }

    private fun StringBuilder.quoted(text: String) {
        append('"')
        for (ch in unicode(text)) when (ch) {
            '"', '\\' -> append('\\').append(ch)
            '\b' -> append("\\b")
            '\u000c' -> append("\\f")
            '\n' -> append("\\n")
            '\r' -> append("\\r")
            '\t' -> append("\\t")
            else -> if (ch < ' ') append("\\u00").append(digits[ch.code shr 4]).append(digits[ch.code and 15])
                    else append(ch)
        }
        append('"')
    }
}
