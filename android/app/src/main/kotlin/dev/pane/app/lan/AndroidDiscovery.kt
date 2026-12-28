package dev.pane.app.lan

import android.annotation.SuppressLint
import android.app.AppOpsManager
import android.content.Context
import android.content.pm.PackageManager
import android.net.nsd.DiscoveryRequest
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.os.Build
import androidx.annotation.RequiresApi
import androidx.core.content.ContextCompat
import java.io.Closeable
import java.net.InetAddress

const val LAN_PERMISSION = "android.permission.ACCESS_LOCAL_NETWORK"

fun androidPermission(context: Context) = LocalNetworkPermissionController(Build.VERSION.SDK_INT) {
    ContextCompat.checkSelfPermission(context, LAN_PERMISSION) == PackageManager.PERMISSION_GRANTED
}

@RequiresApi(34)
internal interface ServiceSubscriptions {
    fun showPicker(callback: NsdManager.ServiceInfoCallback)
    fun watch(service: NsdServiceInfo, callback: NsdManager.ServiceInfoCallback)
    fun unregister(callback: NsdManager.ServiceInfoCallback)
}

/** Stop registration on loss of the grant and discard any already queued NSD results. */
class AndroidDiscovery(
    context: Context, private val permission: LocalNetworkPermissionController,
    private val found: (DiscoveryHint) -> Unit, private val failed: () -> Unit
) : Closeable {
    private val manager by lazy { checkNotNull(context.getSystemService(NsdManager::class.java)) }
    private val main = ContextCompat.getMainExecutor(context)
    private var stopRegistration: (() -> Unit)? = null
    private var stopWatch: (() -> Unit)? = null
    @Volatile private var generation = 0L
    private val observer = permission.observe {
        if (permission.state != LanPermission.SYSTEM_PICKER_GRANTED &&
            (stopRegistration != null || stopWatch != null)) endRegistration()
    }
    private val ops = context.getSystemService(AppOpsManager::class.java)
    private val accessChanged = AppOpsManager.OnOpChangedListener { _, _ ->
        main.execute { permission.refresh() }
    }

    init {
        if (Build.VERSION.SDK_INT >= 37) {
            AppOpsManager.permissionToOp(LAN_PERMISSION)?.let {
                runCatching { ops?.startWatchingMode(it, context.packageName, accessChanged) }
            }
        }
    }

    @Suppress("DEPRECATION")
    @SuppressLint("MissingPermission")
    fun discover() {
        stop()
        if (permission.grant() == null) return failed()
        val ticket = generation
        val listener = object : NsdManager.DiscoveryListener {
            override fun onDiscoveryStarted(type: String) = Unit
            override fun onDiscoveryStopped(type: String) = Unit
            override fun onStopDiscoveryFailed(type: String, code: Int) = Unit
            override fun onServiceLost(info: NsdServiceInfo) = Unit
            override fun onStartDiscoveryFailed(type: String, code: Int) {
                main.execute {
                    if (generation != ticket) return@execute
                    if (code == NsdManager.FAILURE_PERMISSION_DENIED) failure(revoke = true)
                    else failure()
                }
            }

            override fun onServiceFound(info: NsdServiceInfo) {
                main.execute {
                    if (generation != ticket || permission.grant() == null) return@execute
                    try {
                        manager.resolveService(info, object : NsdManager.ResolveListener {
                            override fun onResolveFailed(service: NsdServiceInfo, code: Int) {
                                if (code == NsdManager.FAILURE_PERMISSION_DENIED) main.execute {
                                    if (ticket == generation) failure(revoke = true)
                                }
                            }
                            override fun onServiceResolved(service: NsdServiceInfo) {
                                main.execute {
                                    if (generation == ticket && permission.grant() != null) service.hint()?.let(found)
                                }
                            }
                        })
                    } catch (_: SecurityException) { permission.revoked() }
                    catch (_: RuntimeException) { failure() }
                }
            }
        }
        stopRegistration = { manager.stopServiceDiscovery(listener) }
        try { manager.discoverServices(PANE_NSD, NsdManager.PROTOCOL_DNS_SD, listener) }
        catch (_: SecurityException) { permission.revoked() }
        catch (_: RuntimeException) { failure() }
    }

    private fun failure(revoke: Boolean = false) {
        endRegistration(revoke)
        failed()
    }

    @Suppress("DEPRECATION")
    private fun NsdServiceInfo.hint(selected: InetAddress? = null): DiscoveryHint? {
        val addresses = if (Build.VERSION.SDK_INT >= 34) hostAddresses else listOfNotNull(host)
        return addresses.firstNotNullOfOrNull {
            if (selected != null && it != selected) return@firstNotNullOfOrNull null
            runCatching { DiscoveryHint.parse(serviceType, it, port, attributes) }.getOrNull()
        }
    }

    @RequiresApi(37)
    fun pick() = pick(object : ServiceSubscriptions {
        override fun showPicker(callback: NsdManager.ServiceInfoCallback) {
            val request = DiscoveryRequest.Builder(PANE_NSD.trimEnd('.')).setFlags(DiscoveryRequest.FLAG_SHOW_PICKER).build()
            manager.registerServiceInfoCallback(request, main, callback)
        }

        override fun watch(service: NsdServiceInfo, callback: NsdManager.ServiceInfoCallback) {
            manager.registerServiceInfoCallback(service, main, callback)
        }

        override fun unregister(callback: NsdManager.ServiceInfoCallback) {
            manager.unregisterServiceInfoCallback(callback)
        }
    })

    @RequiresApi(34)
    internal fun pick(subscriptions: ServiceSubscriptions) {
        stop()
        val ticket = generation
        val callback = object : NsdManager.ServiceInfoCallback {
            private fun active() = generation == ticket && stopRegistration != null

            override fun onServiceUpdated(service: NsdServiceInfo) {
                if (active() && stopWatch == null) watchSelection(subscriptions, service, ticket)
            }
            override fun onServiceLost() { if (active()) stop() }
            override fun onServiceLost(service: NsdServiceInfo) = onServiceLost()
            override fun onServiceInfoCallbackRegistrationFailed(code: Int) {
                if (!active()) return
                stopRegistration = null
                if (code == NsdManager.FAILURE_PERMISSION_DENIED) permission.revoked()
                failed()
            }
            override fun onServiceInfoCallbackUnregistered() {
                // Android removes only the one-shot picker. The service subscription stays live.
                if (active()) stopRegistration = null
            }
        }
        stopRegistration = { subscriptions.unregister(callback) }
        try { subscriptions.showPicker(callback) }
        catch (_: SecurityException) { failure(revoke = true) }
        catch (_: RuntimeException) { failure() }
    }

    @RequiresApi(34)
    private fun watchSelection(subscriptions: ServiceSubscriptions, selected: NsdServiceInfo, ticket: Long) {
        val hint = selected.hint() ?: return failure()
        val handle = selected.network?.networkHandle ?: return failure()
        val name = selected.serviceName
        val live = object : NsdManager.ServiceInfoCallback {
            override fun onServiceUpdated(service: NsdServiceInfo) {
                if (generation != ticket) return
                // Ignore address reordering, but never transfer a grant to another endpoint.
                val current = service.hint(hint.business.address)
                if (service.network?.networkHandle != handle || service.serviceName != name ||
                    current == null || current.id != hint.id || current.fingerprintPrefix != hint.fingerprintPrefix ||
                    current.business != hint.business || current.pairing != hint.pairing) {
                    onServiceLost()
                }
            }

            override fun onServiceLost() { if (generation == ticket) stop() }
            override fun onServiceLost(service: NsdServiceInfo) = onServiceLost()
            override fun onServiceInfoCallbackRegistrationFailed(code: Int) = disconnected()
            override fun onServiceInfoCallbackUnregistered() = disconnected()

            private fun disconnected() {
                if (generation != ticket) return
                stopWatch = null // Android already removed this callback.
                failure(revoke = true)
            }
        }
        stopWatch = { subscriptions.unregister(live) }
        try { subscriptions.watch(selected, live) }
        catch (_: RuntimeException) {
            // Includes SecurityException. Do not publish the grant if monitoring failed.
            return failure(revoke = true)
        }
        if (generation != ticket || stopWatch == null) return
        permission.picked(hint, handle)
        found(hint)
    }

    private fun endRegistration(revoke: Boolean = false) {
        generation++
        val unregister = stopRegistration
        val unwatch = stopWatch
        stopRegistration = null
        stopWatch = null
        if (revoke) permission.revoked()
        runCatching { unwatch?.invoke() }
        runCatching { unregister?.invoke() }
    }

    fun stop() = endRegistration(revoke = permission.state == LanPermission.SYSTEM_PICKER_GRANTED)

    override fun close() {
        runCatching { ops?.stopWatchingMode(accessChanged) }
        observer.close()
        stop()
    }
}
