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

const val LAN_PERMISSION = "android.permission.ACCESS_LOCAL_NETWORK"

fun androidPermission(context: Context) = LocalNetworkPermissionController(Build.VERSION.SDK_INT) {
    ContextCompat.checkSelfPermission(context, LAN_PERMISSION) == PackageManager.PERMISSION_GRANTED
}

/** Stop registration on loss of the grant and discard any already queued NSD results. */
class AndroidDiscovery(
    context: Context, private val permission: LocalNetworkPermissionController,
    private val found: (DiscoveryHint) -> Unit, private val failed: () -> Unit
) : Closeable {
    private val manager by lazy { checkNotNull(context.getSystemService(NsdManager::class.java)) }
    private val main = ContextCompat.getMainExecutor(context)
    private var stopRegistration: (() -> Unit)? = null
    private var picking = false
    @Volatile private var generation = 0L
    private val observer = permission.observe {
        if (!(picking && permission.state == LanPermission.SYSTEM_PICKER_GRANTED)) stop()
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
        if (permission.grant() == null) return failed()
        stop()
        val ticket = generation
        val listener = object : NsdManager.DiscoveryListener {
            override fun onDiscoveryStarted(type: String) = Unit
            override fun onDiscoveryStopped(type: String) = Unit
            override fun onStopDiscoveryFailed(type: String, code: Int) = Unit
            override fun onServiceLost(info: NsdServiceInfo) = Unit
            override fun onStartDiscoveryFailed(type: String, code: Int) {
                main.execute { if (generation == ticket) failure(code) }
            }

            override fun onServiceFound(info: NsdServiceInfo) {
                main.execute {
                    if (generation != ticket || permission.grant() == null) return@execute
                    try {
                        manager.resolveService(info, object : NsdManager.ResolveListener {
                            override fun onResolveFailed(service: NsdServiceInfo, code: Int) {
                                if (code == NsdManager.FAILURE_PERMISSION_DENIED) main.execute {
                                    if (ticket == generation) failure(code)
                                }
                            }
                            override fun onServiceResolved(service: NsdServiceInfo) {
                                main.execute {
                                    if (generation == ticket && permission.grant() != null) deliver(service, false)
                                }
                            }
                        })
                    } catch (_: SecurityException) { permission.revoked() }
                    catch (_: RuntimeException) { failure(-1) }
                }
            }
        }
        stopRegistration = { manager.stopServiceDiscovery(listener) }
        try { manager.discoverServices(PANE_NSD, NsdManager.PROTOCOL_DNS_SD, listener) }
        catch (_: SecurityException) { permission.revoked() }
        catch (_: RuntimeException) { failure(-1) }
    }

    private fun failure(code: Int) {
        endRegistration()
        if (code == NsdManager.FAILURE_PERMISSION_DENIED) permission.revoked()
        failed()
    }

    @Suppress("DEPRECATION")
    private fun deliver(service: NsdServiceInfo, picker: Boolean) {
        val addresses = if (Build.VERSION.SDK_INT >= 34) service.hostAddresses else listOfNotNull(service.host)
        val hint = addresses.firstNotNullOfOrNull {
            runCatching { DiscoveryHint.parse(service.serviceType, it, service.port, service.attributes) }.getOrNull()
        }
        if (hint != null) {
            if (picker && Build.VERSION.SDK_INT >= 34) permission.picked(hint, service.network?.networkHandle)
            found(hint)
        } else if (picker) failure(-1)
    }

    @RequiresApi(37)
    fun pick() {
        val callback = beginPicker()
        try {
            val request = DiscoveryRequest.Builder(PANE_NSD.trimEnd('.')).setFlags(DiscoveryRequest.FLAG_SHOW_PICKER).build()
            manager.registerServiceInfoCallback(request, main, callback)
        } catch (_: SecurityException) { failure(NsdManager.FAILURE_PERMISSION_DENIED) }
        catch (_: RuntimeException) { failure(-1) }
    }

    @RequiresApi(34)
    internal fun beginPicker(): NsdManager.ServiceInfoCallback {
        stop()
        picking = true
        val ticket = generation
        val callback = object : NsdManager.ServiceInfoCallback {
            override fun onServiceUpdated(service: NsdServiceInfo) {
                if (generation == ticket && picking) deliver(service, true)
            }
            override fun onServiceLost() { if (generation == ticket) stop() }
            override fun onServiceLost(service: NsdServiceInfo) = onServiceLost()
            override fun onServiceInfoCallbackRegistrationFailed(code: Int) { if (generation == ticket) failure(code) }
            override fun onServiceInfoCallbackUnregistered() {
                if (generation != ticket) return
                // FLAG_SHOW_PICKER completes registration after returning a service. The grant
                // outlives that registration and remains scoped to the selected network.
                stopRegistration = null
                picking = false
            }
        }
        stopRegistration = { manager.unregisterServiceInfoCallback(callback) }
        return callback
    }

    private fun endRegistration() {
        generation++
        val unregister = stopRegistration
        stopRegistration = null
        picking = false
        runCatching { unregister?.invoke() }
    }

    fun stop() {
        endRegistration()
        if (permission.state == LanPermission.SYSTEM_PICKER_GRANTED) permission.revoked()
    }

    override fun close() {
        runCatching { ops?.stopWatchingMode(accessChanged) }
        observer.close()
        stop()
    }
}
