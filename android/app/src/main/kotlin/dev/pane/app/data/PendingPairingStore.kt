package dev.pane.app.data

import android.annotation.SuppressLint
import android.content.SharedPreferences
import dev.pane.app.protocol.PendingPairing
import dev.pane.app.protocol.base64Url
import dev.pane.app.protocol.decodeUrl
import dev.pane.app.security.KeyProtector
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.DataInputStream
import java.io.DataOutputStream
import javax.crypto.AEADBadTagException

/** One durable exchange, serialized by PaneRepository. Bind the seal to this phone
 * and format. Only ciphertext is ever converted into a preferences string. */
internal class PendingPairingStore(private val prefs: SharedPreferences, private val protector: KeyProtector) {
    private val key = "pending"
    private fun purpose(phoneId: String) = "pairing-pending/v1/$phoneId"

    fun save(phoneId: String, pending: PendingPairing, scalar: ByteArray) {
        require(scalar.size == 32)
        val metadata = ByteArrayOutputStream()
        DataOutputStream(metadata).use { out ->
            with(pending) {
                out.writeUTF(hostDeviceId)
                out.writeUTF(hostPin)
                out.writeUTF(hostNonce)
                out.writeUTF(transcriptDigest)
                out.writeUTF(sas)
                out.writeUTF(displayName)
                out.writeUTF(lanAuthority)
                out.writeLong(expiresAtEpochSec)
                out.writeLong(recoveryExpiresAtEpochSec)
            }
        }
        // Avoid passing the scalar through a String or a growable stream with unwipeable copies.
        val bytes = scalar + metadata.toByteArray()
        val sealed = try { protector.seal(purpose(phoneId), bytes) } finally { bytes.fill(0) }
        commit(sealed.base64Url())
    }

    fun read(phoneId: String, now: Long, useKey: ((PendingPairing, ByteArray) -> Unit)? = null): PendingPairing? {
        val encoded = prefs.getString(key, null) ?: return null
        val bytes = try {
            protector.open(purpose(phoneId), encoded.decodeUrl())
        } catch (_: AEADBadTagException) {
            clear()
            return null
        } catch (_: IllegalArgumentException) {
            clear()
            return null
        }
        try {
            val pending = DataInputStream(ByteArrayInputStream(bytes, 32, bytes.size - 32)).use { input ->
                with(input) {
                    PendingPairing(readUTF(), readUTF(), readUTF(), readUTF(), readUTF(), readUTF(), readUTF(),
                        readLong(), readLong()).also { check(available() == 0) }
                }
            }
            if (now >= pending.recoveryExpiresAtEpochSec) {
                clear()
                return null
            }
            if (useKey != null) {
                val scalar = bytes.copyOfRange(0, 32)
                try { useKey(pending, scalar) } finally { scalar.fill(0) }
            }
            return pending
        } finally { bytes.fill(0) }
    }

    fun clear() = commit(null)

    // KTX edit discards commit's success flag. A failed disk write can still change
    // the in-memory map, so roll it back before returning control to the caller.
    @SuppressLint("UseKtx")
    private fun commit(value: String?) {
        val before = prefs.getString(key, null)
        val editor = prefs.edit()
        editor.putString(key, value)
        if (!editor.commit()) {
            prefs.edit().putString(key, before).apply()
            error("Could not persist pending pairing")
        }
    }
}
