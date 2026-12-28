package dev.pane.app.security

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

interface KeyProtector {
    val alias: String
    fun seal(purpose: String, plaintext: ByteArray): ByteArray
    fun open(purpose: String, blob: ByteArray): ByteArray
}

/** v1 || 96-bit random IV || ciphertext || 128-bit tag. Let Keystore generate the IV. */
class GcmProtector(override val alias: String, private val key: SecretKey) : KeyProtector {
    private fun Cipher.bind(purpose: String) {
        require(purpose.isNotBlank())
        updateAAD("pane/v1/keystore\u0000$alias\u0000$purpose".encodeToByteArray())
    }

    override fun seal(purpose: String, plaintext: ByteArray): ByteArray {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, key)
        cipher.bind(purpose)
        require(cipher.iv.size == 12)
        return byteArrayOf(1) + cipher.iv + cipher.doFinal(plaintext)
    }

    override fun open(purpose: String, blob: ByteArray): ByteArray {
        require(blob.size >= 29 && blob[0].toInt() == 1)
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(128, blob, 1, 12))
        cipher.bind(purpose)
        return cipher.doFinal(blob, 13, blob.size - 13)
    }
}

object AndroidKeyProtector {
    private const val ALIAS = "dev.pane.app.wrap.v1"

    @Synchronized fun load(): KeyProtector {
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val key = if (store.containsAlias(ALIAS)) {
            store.getKey(ALIAS, null) as SecretKey
        } else {
            val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
            generator.init(
                KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                    .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                    .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                    .setKeySize(256)
                    .setRandomizedEncryptionRequired(true)
                    .build()
            )
            generator.generateKey()
        }
        return GcmProtector(ALIAS, key)
    }
}
