package dev.pane.app.transport

import dev.pane.app.protocol.hex
import dev.pane.app.protocol.pinFormat
import dev.pane.app.protocol.sha256
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.security.crypto
import org.bouncycastle.jsse.provider.BouncyCastleJsseProvider
import java.net.Socket
import java.security.Principal
import java.security.cert.CertificateException
import java.security.cert.X509Certificate
import javax.net.ssl.*

class HostKeyChangedException : CertificateException("Host identity changed. Pair again.")

internal class HostTrust(private val pin: String) : X509TrustManager {
    init { require(pin.matches(pinFormat)) }
    @Volatile var changed = false
        private set

    fun matches(cert: X509Certificate): Boolean = cert.publicKey.encoded.sha256().hex() == pin

    override fun checkServerTrusted(chain: Array<out X509Certificate>, authType: String) {
        val leaf = chain.firstOrNull() ?: throw CertificateException("No host identity")
        if (!matches(leaf)) {
            changed = true
            throw HostKeyChangedException()
        }
        leaf.checkValidity()
    }
    override fun checkClientTrusted(chain: Array<out X509Certificate>, authType: String): Unit =
        throw CertificateException("Client-only trust policy")
    override fun getAcceptedIssuers(): Array<X509Certificate> = emptyArray()
}

/** BCJSSE supplies TLS 1.3 with Ed25519 client authentication also on pre-29 devices. */
internal fun tls(identity: DeviceIdentity, trust: X509TrustManager): SSLContext {
    val leaf = identity.certificate()
    val keys = object : X509ExtendedKeyManager() {
        override fun chooseClientAlias(types: Array<out String>, issuers: Array<out Principal>?, socket: Socket?) =
            identity.id.takeIf { types.any { it.equals("Ed25519", true) || it.equals("EdDSA", true) } }

        override fun getClientAliases(type: String, issuers: Array<out Principal>?) = arrayOf(identity.id)
        override fun getPrivateKey(alias: String?) = identity.keys.private.takeIf { alias == identity.id }
        override fun getCertificateChain(alias: String?) = arrayOf(leaf).takeIf { alias == identity.id }
        override fun chooseServerAlias(type: String?, issuers: Array<out Principal>?, socket: Socket?): String? = null
        override fun getServerAliases(type: String?, issuers: Array<out Principal>?): Array<String>? = null
    }
    return SSLContext.getInstance("TLS", BouncyCastleJsseProvider(crypto)).apply {
        init(arrayOf(keys), arrayOf(trust), null)
    }
}
