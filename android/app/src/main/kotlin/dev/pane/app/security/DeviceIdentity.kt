package dev.pane.app.security

import dev.pane.app.protocol.*
import org.bouncycastle.asn1.x500.X500Name
import org.bouncycastle.cert.jcajce.JcaX509CertificateConverter
import org.bouncycastle.cert.jcajce.JcaX509v3CertificateBuilder
import org.bouncycastle.jce.provider.BouncyCastleProvider
import org.bouncycastle.operator.jcajce.JcaContentSignerBuilder
import java.math.BigInteger
import java.security.*
import java.security.cert.X509Certificate
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.X509EncodedKeySpec
import java.util.Date

// Use private provider instances. Never replace Android's system security providers.
internal val crypto by lazy { BouncyCastleProvider() }

class DeviceIdentity private constructor(val id: String, internal val keys: KeyPair) {
    val spki: ByteArray get() = keys.public.encoded
    val pin = spki.sha256().hex()

    fun sign(bytes: ByteArray): ByteArray = Signature.getInstance("Ed25519", crypto).run {
        initSign(keys.private)
        update(bytes)
        sign()
    }

    internal fun certificate(): X509Certificate {
        val name = X500Name("CN=Pane")
        val now = System.currentTimeMillis()
        val holder = JcaX509v3CertificateBuilder(
            name, BigInteger(159, SecureRandom()).setBit(158), Date(now - 300_000),
            Date(now + 86_400_000), name, keys.public
        ).build(JcaContentSignerBuilder("Ed25519").setProvider(crypto).build(keys.private))
        return JcaX509CertificateConverter().setProvider(crypto).getCertificate(holder)
    }

    fun seal(protector: KeyProtector): ByteArray {
        val pkcs8 = keys.private.encoded
        return try { protector.seal("identity/$id/$pin", pkcs8) } finally { pkcs8.fill(0) }
    }

    companion object {
        fun generate(): DeviceIdentity {
            val keys = KeyPairGenerator.getInstance("Ed25519", crypto).generateKeyPair()
            return DeviceIdentity(keys.public.encoded.sha256().base64Url(), keys)
        }

        fun restore(id: String, spki: ByteArray, sealed: ByteArray, protector: KeyProtector): DeviceIdentity {
            require(spki.sha256().base64Url() == id)
            val pkcs8 = protector.open("identity/$id/" + spki.sha256().hex(), sealed)
            return try {
                val factory = KeyFactory.getInstance("Ed25519", crypto)
                val keys = KeyPair(factory.generatePublic(X509EncodedKeySpec(spki)), factory.generatePrivate(PKCS8EncodedKeySpec(pkcs8)))
                DeviceIdentity(id, keys).also { verify(spki, spki, it.sign(spki)) }
            } finally { pkcs8.fill(0) }
        }

        fun verify(spki: ByteArray, bytes: ByteArray, proof: ByteArray) {
            val key = KeyFactory.getInstance("Ed25519", crypto).generatePublic(X509EncodedKeySpec(spki))
            require(key.encoded.contentEquals(spki))
            Signature.getInstance("Ed25519", crypto).run {
                initVerify(key)
                update(bytes)
                require(verify(proof))
            }
        }
    }
}
