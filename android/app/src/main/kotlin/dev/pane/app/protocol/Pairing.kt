package dev.pane.app.protocol

import com.google.gson.JsonObject
import com.google.gson.JsonPrimitive
import dev.pane.app.security.DeviceIdentity
import org.bouncycastle.crypto.digests.SHA256Digest
import org.bouncycastle.crypto.generators.HKDFBytesGenerator
import org.bouncycastle.crypto.params.HKDFParameters
import org.bouncycastle.math.ec.rfc7748.X25519
import java.nio.ByteBuffer
import java.security.SecureRandom
import java.time.Duration
import java.time.Instant

object Pairing {
    fun proof(role: String, challenge: JsonObject): ByteArray {
        require(role == "host" || role == "phone")
        return "pane/v1/pairing/$role\u0000".encodeToByteArray() + Wire.canonical(challenge)
    }

    fun sas(digest: ByteArray): String {
        val prefix = ByteBuffer.wrap(digest).int.toLong() and 0xffffffffL
        return (prefix % 1_000_000).toString().padStart(6, '0')
    }

    fun derive(shared: ByteArray, digest: ByteArray): ByteArray {
        require(shared.size == 32 && shared.any { it != 0.toByte() } && digest.size == 32)
        val generator = HKDFBytesGenerator(SHA256Digest())
        generator.init(HKDFParameters(shared, digest, "pane/v1/per_device_pairing_key".encodeToByteArray()))
        return ByteArray(32).also { generator.generateBytes(it, 0, it.size) }
    }

    internal fun signedRequest(action: String, digest: String, phone: DeviceIdentity) = JsonObject().apply {
        require(action == "recover" || action == "ack")
        require(digest.matches(pinFormat))
        addProperty("kind", "pairing_$action")
        addProperty("transcriptDigest", digest)
        addProperty("phoneSignature", phone.sign("pane/v1/pairing/$action\u0000$digest".encodeToByteArray()).base64Url())
    }
}

/** Only non-secret fields leave the sealed store. The private scalar is used in a scoped callback. */
internal data class PendingPairing(
    val hostDeviceId: String, val hostPin: String, val hostNonce: String,
    val transcriptDigest: String, val sas: String, val displayName: String, val lanAuthority: String,
    val expiresAtEpochSec: Long, val recoveryExpiresAtEpochSec: Long
) {
    fun confirm(confirmation: JsonObject, privateKey: ByteArray, store: (String, ByteArray) -> Unit) {
        confirmation.exactly("kind", "transcriptDigest", "sas", "sasMatched", "hostConfirmed")
        require(confirmation.string("kind") == "sas_confirmation" && confirmation.string("sas") == sas)
        require(confirmation.string("transcriptDigest") == transcriptDigest)
        require(confirmation["sasMatched"] == JsonPrimitive(true) && confirmation["hostConfirmed"] == JsonPrimitive(true))
        val digest = transcriptDigest.hexToByteArray()
        require(Pairing.sas(digest) == sas)
        val shared = ByteArray(32)
        try {
            require(X25519.calculateAgreement(privateKey, 0, hostNonce.decodeUrl(32), 0, shared, 0))
            val secret = Pairing.derive(shared, digest)
            try { store(hostDeviceId, secret) } finally { secret.fill(0) }
        } finally { shared.fill(0) }
    }
}

/** Only the pinned pairing transport can supply a PC confirmation for this live exchange. */
internal class PairingExchange(
    invite: JsonObject,
    private val phone: DeviceIdentity,
    private val now: () -> Instant = Instant::now
) {
    val invite = invite.deepCopy()
    val pin = invite.string("hostKeyFingerprint")
    init { validateInvite(this.invite, now()) }
    private val ephemeral = ByteArray(32).also { X25519.generatePrivateKey(SecureRandom(), it) }
    val phoneNonce = ByteArray(32).also { X25519.generatePublicKey(ephemeral, 0, it, 0) }.base64Url()
    private var challenge: JsonObject? = null
    private lateinit var digest: ByteArray
    private var finished = false

    companion object {
        fun validateInvite(invite: JsonObject, now: Instant) {
            val fields = setOf("kind", "hostKeyFingerprint", "inviteToken", "expiresAt", "singleUse")
            require(invite.keySet() == fields || invite.keySet() == fields + "lanHints")
            require(invite.string("kind") == "invite" && invite["singleUse"] == JsonPrimitive(true))
            require(invite.string("hostKeyFingerprint").matches(pinFormat))
            invite.string("inviteToken").decodeUrl(32)
            invite["lanHints"]?.asJsonArray?.let { hints ->
                require(hints.size() > 0 && hints.all { it is JsonPrimitive && it.isString && it.asString.isNotBlank() })
            }
            checkExpiry(invite, now)
        }

        private fun checkExpiry(value: JsonObject, at: Instant): Instant {
            val text = value.string("expiresAt")
            require(text.endsWith('Z'))
            val expiry = Instant.parse(text)
            // paned MaxLifetime (five minutes) plus the 30-second clock allowance.
            require(expiry > at && expiry <= at.plusSeconds(330))
            return expiry
        }
    }

    val approvalTimeoutMs: Long get() =
        Duration.between(now(), Instant.parse(invite.string("expiresAt"))).toMillis().coerceIn(15_000L, 330_000L)

    fun respond(value: JsonObject, signature: String): JsonObject {
        check(challenge == null)
        val at = now()
        val inviteExpiry = checkExpiry(invite, at)
        value.exactly("kind", "hostDeviceId", "phoneDeviceId", "hostIdentityKey", "phoneIdentityKey",
            "inviteDigest", "hostNonce", "phoneNonce", "expiresAt")
        require(checkExpiry(value, at) <= inviteExpiry)
        require(value.string("kind") == "challenge" && value.string("hostDeviceId").matches(deviceIdFormat))
        require(value.string("hostDeviceId") != phone.id)
        require(value.string("phoneDeviceId") == phone.id && value.string("phoneIdentityKey") == phone.spki.base64Url())
        require(value.string("phoneNonce") == phoneNonce)
        require(value.string("inviteDigest") == Wire.canonical(invite).sha256().hex())
        val hostKey = value.string("hostIdentityKey").decodeUrl()
        require(hostKey.sha256().hex() == pin)
        val hostNonce = value.string("hostNonce")
        require(hostNonce != phoneNonce)
        hostNonce.decodeUrl(32)
        DeviceIdentity.verify(hostKey, Pairing.proof("host", value), signature.decodeUrl(64))
        val response = JsonObject().apply {
            addProperty("kind", "response")
            add("challenge", value.deepCopy())
            addProperty("hostSignature", signature)
            addProperty("phoneSignature", phone.sign(Pairing.proof("phone", value)).base64Url())
        }
        digest = Wire.canonical(response).sha256()
        challenge = value.deepCopy()
        return response
    }

    val sas get() = Pairing.sas(digest)
    val transcriptDigest get() = digest.hex()

    fun checkLive() {
        val at = now()
        val inviteExpiry = checkExpiry(invite, at)
        require(checkExpiry(checkNotNull(challenge), at) <= inviteExpiry)
    }

    fun consume(displayName: String, authority: String, save: (PendingPairing, ByteArray) -> Unit): PendingPairing {
        val verified = checkNotNull(challenge)
        check(!finished)
        finished = true
        try {
            checkLive()
            return PendingPairing(verified.string("hostDeviceId"), pin, verified.string("hostNonce"),
                transcriptDigest, sas, displayName, authority, Instant.parse(invite.string("expiresAt")).epochSecond,
                now().epochSecond + 600).also { save(it, ephemeral) }
        } finally { wipe() }
    }

    fun finish(confirmation: JsonObject, store: (String, ByteArray) -> Unit) {
        consume("", "") { pending, key -> pending.confirm(confirmation, key, store) }
    }

    fun wipe() = ephemeral.fill(0)
}
