package dev.pane.app.auth

import android.os.Build
import androidx.biometric.BiometricManager
import androidx.biometric.BiometricManager.Authenticators.*
import androidx.biometric.BiometricPrompt
import androidx.core.content.ContextCompat
import androidx.fragment.app.FragmentActivity

class AndroidPrompt(private val activity: FragmentActivity) : Prompt {
    private var pending: ((Boolean) -> Unit)? = null
    private val prompt: BiometricPrompt = BiometricPrompt(activity, ContextCompat.getMainExecutor(activity),
        object : BiometricPrompt.AuthenticationCallback() {
            override fun onAuthenticationSucceeded(result: BiometricPrompt.AuthenticationResult) = complete(true)
            override fun onAuthenticationError(code: Int, errString: CharSequence) = complete(false)
            override fun onAuthenticationFailed() {
                promptCancel()
                complete(false)
            }
        })

    private fun complete(ok: Boolean) {
        val callback = pending
        pending = null
        callback?.invoke(ok)
    }

    private fun promptCancel() = prompt.cancelAuthentication()
    fun cancel() {
        if (pending != null) {
            promptCancel()
            complete(false)
        }
    }

    override fun authenticate(target: Target?, policy: Policy, result: (Boolean) -> Unit) {
        val credential = policy == Policy.STRONG_OR_CREDENTIAL && Build.VERSION.SDK_INT >= 30
        val allowed = if (credential) BIOMETRIC_STRONG or DEVICE_CREDENTIAL else BIOMETRIC_STRONG
        if (pending != null || BiometricManager.from(activity).canAuthenticate(allowed) != BiometricManager.BIOMETRIC_SUCCESS) {
            return result(false)
        }
        pending = result
        val info = BiometricPrompt.PromptInfo.Builder()
            .setTitle(target?.operationType?.name?.replace('_', ' ') ?: "Unlock Pane")
            .setAllowedAuthenticators(allowed)
        if (target != null) info.setDescription(target.targetId + "\n" + target.targetDigest)
        if (!credential) info.setNegativeButtonText("Cancel")
        try { prompt.authenticate(info.build()) } catch (_: RuntimeException) { complete(false) }
    }
}
