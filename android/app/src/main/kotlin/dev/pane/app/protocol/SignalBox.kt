package dev.pane.app.protocol

import com.google.gson.JsonObject
import org.bouncycastle.crypto.digests.SHA256Digest
import org.bouncycastle.crypto.generators.HKDFBytesGenerator
import org.bouncycastle.crypto.params.HKDFParameters
import java.security.SecureRandom
import javax.crypto.Cipher
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

data class SignalBoxEnvelope(val version: Int = 1, val nonce: String, val ciphertext: String) {
    fun toJson(): JsonObject = JsonObject().apply {
        addProperty("v", version)
        addProperty("nonce", nonce)
        addProperty("ciphertext", ciphertext)
    }

    companion object {
        fun parse(obj: JsonObject): SignalBoxEnvelope {
            obj.exactly("v", "nonce", "ciphertext")
            val version = obj["v"]
            require(version is com.google.gson.JsonPrimitive && version.isNumber && version.asString == "1")
            val nonce = obj.string("nonce")
            val ciphertext = obj.string("ciphertext")
            nonce.decodeUrl(12)
            require(ciphertext.decodeUrl().size >= 16)
            return SignalBoxEnvelope(1, nonce, ciphertext)
        }
    }
}

object SignalBox {
    private const val BOX_INFO = "pane/v1/signal-box"
    private val channelPattern = Regex("[A-Za-z0-9_-]{43}")
    private val random = SecureRandom()
    const val MAX_BODY_BYTES = 16384

    fun isValidChannel(channelId: String): Boolean = channelPattern.matches(channelId)

    private fun deriveKey(key: ByteArray, channelId: String): ByteArray {
        require(key.size == 32 && isValidChannel(channelId))
        val generator = HKDFBytesGenerator(SHA256Digest())
        generator.init(HKDFParameters(key, channelId.encodeToByteArray(), BOX_INFO.encodeToByteArray()))
        return ByteArray(32).also { generator.generateBytes(it, 0, it.size) }
    }

    private fun aad(channelId: String): ByteArray = "$BOX_INFO\u0000$channelId".encodeToByteArray()

    fun seal(key: ByteArray, channelId: String, plaintext: ByteArray): SignalBoxEnvelope {
        val nonce = ByteArray(12).also { random.nextBytes(it) }
        return sealWithNonce(key, channelId, plaintext, nonce)
    }

    internal fun sealWithNonce(
        key: ByteArray,
        channelId: String,
        plaintext: ByteArray,
        nonce: ByteArray
    ): SignalBoxEnvelope {
        require(nonce.size == 12)
        // Plaintext MUST be valid UTF-8 JSON bytes.
        Wire.parse(plaintext)
        val derived = deriveKey(key, channelId)
        return try {
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.ENCRYPT_MODE, SecretKeySpec(derived, "AES"), GCMParameterSpec(128, nonce))
            cipher.updateAAD(aad(channelId))
            val ciphertext = cipher.doFinal(plaintext)
            SignalBoxEnvelope(1, nonce.base64Url(), ciphertext.base64Url())
        } finally {
            derived.fill(0)
        }
    }

    fun open(key: ByteArray, channelId: String, box: SignalBoxEnvelope): ByteArray {
        require(box.version == 1)
        val nonce = box.nonce.decodeUrl(12)
        val ciphertext = box.ciphertext.decodeUrl()
        require(ciphertext.size >= 16)
        val derived = deriveKey(key, channelId)
        return try {
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.DECRYPT_MODE, SecretKeySpec(derived, "AES"), GCMParameterSpec(128, nonce))
            cipher.updateAAD(aad(channelId))
            val plaintext = cipher.doFinal(ciphertext)
            Wire.parse(plaintext)
            plaintext
        } catch (e: Exception) {
            throw IllegalArgumentException("Invalid signal box", e)
        } finally {
            derived.fill(0)
        }
    }
}
