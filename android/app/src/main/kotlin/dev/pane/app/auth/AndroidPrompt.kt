package dev.pane.app.auth

import android.os.Build
import androidx.annotation.StringRes
import androidx.biometric.BiometricManager
import androidx.biometric.BiometricManager.Authenticators.*
import androidx.biometric.BiometricPrompt
import androidx.core.content.ContextCompat
import androidx.fragment.app.FragmentActivity
import androidx.lifecycle.ViewModel
import androidx.lifecycle.ViewModelProvider
import dev.pane.app.R

@get:StringRes
internal val OperationType.promptTitle: Int
    get() = when (this) {
        OperationType.DELETE_FILE -> R.string.delete_file
        OperationType.AGENT_APPROVAL -> R.string.agent_approval
        OperationType.AGENT_REJECTION -> R.string.agent_rejection
        OperationType.REMOTE_CONTROL -> R.string.remote_control
        OperationType.REDUCE_SECURITY_LEVEL -> R.string.reduce_security_level
    }

// AndroidX routes callbacks through a single activity-scoped ViewModel, including across recreation.
internal class PromptSlot : ViewModel() {
    var pending: ((Boolean) -> Unit)? = null
    var draining = false
}

class AndroidPrompt(
    private val activity: FragmentActivity,
    private val canAuthenticate: (Int) -> Int = BiometricManager.from(activity)::canAuthenticate
) : Prompt {
    private val slot = ViewModelProvider(activity)[PromptSlot::class.java]
    private val prompt: BiometricPrompt = BiometricPrompt(activity, ContextCompat.getMainExecutor(activity),
        object : BiometricPrompt.AuthenticationCallback() {
            override fun onAuthenticationSucceeded(result: BiometricPrompt.AuthenticationResult) = complete(true)
            override fun onAuthenticationError(code: Int, errString: CharSequence) = complete(false)
            // A failed match isn't terminal in AndroidX. Abort instead of allowing another attempt.
            override fun onAuthenticationFailed() = cancel()
        })

    private fun complete(ok: Boolean) {
        if (slot.draining) {
            slot.draining = false
            return
        }
        val callback = slot.pending
        slot.pending = null
        callback?.invoke(ok)
    }

    fun cancel() {
        val callback = slot.pending ?: return
        // A success may already be queued on the main executor. Reserve this slot for its
        // terminal callback, even if the caller immediately starts another operation.
        slot.draining = true
        slot.pending = null
        try { prompt.cancelAuthentication() } finally { callback(false) }
    }

    internal fun strongAvailable() = canAuthenticate(BIOMETRIC_STRONG) == BiometricManager.BIOMETRIC_SUCCESS

    override fun authenticate(target: Target?, policy: Policy, result: (Boolean) -> Unit) {
        val credential = policy == Policy.STRONG_OR_CREDENTIAL && Build.VERSION.SDK_INT >= 30
        val allowed = if (credential) BIOMETRIC_STRONG or DEVICE_CREDENTIAL else BIOMETRIC_STRONG
        if (slot.draining || slot.pending != null || canAuthenticate(allowed) != BiometricManager.BIOMETRIC_SUCCESS) {
            return result(false)
        }
        slot.pending = result
        val info = BiometricPrompt.PromptInfo.Builder()
            .setTitle(activity.getString(target?.operationType?.promptTitle ?: R.string.unlock))
            .setAllowedAuthenticators(allowed)
        if (target != null) info.setDescription(target.targetId + "\n" + target.targetDigest)
        if (!credential) info.setNegativeButtonText(activity.getString(R.string.cancel))
        try { prompt.authenticate(info.build()) } catch (_: RuntimeException) { complete(false) }
    }
}
