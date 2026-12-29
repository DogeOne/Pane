package dev.pane.app

import android.hardware.biometrics.BiometricManager
import android.os.Looper
import androidx.biometric.BiometricPrompt
import androidx.fragment.app.FragmentActivity
import dev.pane.app.auth.*
import dev.pane.app.auth.Target
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.annotation.LooperMode
import org.robolectric.shadow.api.Shadow
import org.robolectric.shadows.ShadowBiometricManager

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], manifest = Config.NONE)
@ConscryptMode(ConscryptMode.Mode.OFF)
@LooperMode(LooperMode.Mode.PAUSED)
class AuthGateTest {
    private var now = 1000L
    private var accepted = true
    private val gate = AuthGate(Prompt { _, _, done -> done(accepted) }, { now }, autoLockMs = 5000)
    private val target = Target(OperationType.DELETE_FILE, "file", "a".repeat(64))

    private fun issue(value: Target = target): OperationAuthToken {
        var token: OperationAuthToken? = null
        gate.authorize(value) { token = it }
        return checkNotNull(token)
    }

    @Test fun initiallyLockedAndRelocksAtDeadline() {
        assertTrue(gate.locked)
        gate.authorize(target) { assertNull(it) }
        gate.unlock { assertTrue(it) }
        val issued = issue()
        gate.background()
        now += 4999
        gate.foreground()
        assertFalse(gate.locked)
        assertFalse(gate.consume(issued, target))
        gate.background()
        now += 5000
        gate.foreground()
        assertTrue(gate.locked)
        accepted = false
        gate.unlock { assertFalse(it) }
        assertTrue(gate.locked)
    }

    @Test fun targetBindingExpiryConsumptionAndCancellation() {
        gate.unlock { assertTrue(it) }
        for (op in OperationType.entries) {
            val value = target.copy(operationType = op)
            val token = issue(value)
            assertTrue(gate.consume(token, value))
            assertFalse(gate.consume(token, value))
        }
        assertFalse(gate.consume(issue(), target.copy(targetId = "other")))
        assertFalse(gate.consume(issue(), target.copy(targetDigest = "b".repeat(64))))
        assertFalse(gate.consume(issue(), target.copy(operationType = OperationType.REMOTE_CONTROL)))
        val expired = issue()
        now = expired.expiresAt
        assertFalse(gate.consume(expired, target))
        accepted = false
        var calls = 0
        gate.authorize(target) { assertNull(it); calls++ }
        assertEquals(1, calls)
    }

    @Test fun staleCallbacksNeverUnlockAndSensitiveOperationsAlwaysRequireStrong() {
        val replies = mutableListOf<(Boolean) -> Unit>()
        val policies = mutableListOf<Policy>()
        val gate = AuthGate(Prompt { _, policy, done -> policies.add(policy); replies.add(done) },
            { now }, openPolicy = Policy.STRONG_OR_CREDENTIAL)
        gate.unlock { fail() }
        gate.background()
        gate.foreground()
        replies[0](true)
        assertTrue(gate.locked)
        gate.unlock { assertTrue(it) }
        replies[1](true)
        gate.authorize(target.copy(operationType = OperationType.REDUCE_SECURITY_LEVEL)) { assertNull(it) }
        replies[2](false)
        replies[2](true)
        assertEquals(listOf(Policy.STRONG_OR_CREDENTIAL, Policy.STRONG_OR_CREDENTIAL, Policy.STRONG), policies)
    }

    @Test fun queuedAndroidSuccessCannotFulfillAnotherTargetAfterCancel() {
        Robolectric.buildActivity(FragmentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            Shadow.extract<ShadowBiometricManager>(activity.getSystemService(BiometricManager::class.java)).apply {
                setCanAuthenticate(true)
                setAuthenticatorType(BiometricManager.Authenticators.BIOMETRIC_STRONG)
            }
            val android = AndroidPrompt(activity)
            val gate = AuthGate(Prompt { value, policy, result ->
                if (value == null) result(true) else android.authenticate(value, policy, result)
            }, { now })
            gate.unlock { assertTrue(it) }

            // Exercise AndroidX's actual executor, leaving its success runnable on the main looper.
            fun queueSuccess() {
                val manager = activity.supportFragmentManager
                manager.executePendingTransactions()
                val fragment = manager.fragments.single { it.javaClass.simpleName == "BiometricFragment" }
                val type = BiometricPrompt.AuthenticationResult::class.java
                val result = type.declaredConstructors.single().apply { isAccessible = true }
                    .newInstance(null, BiometricPrompt.AUTHENTICATION_RESULT_TYPE_BIOMETRIC)
                fragment.javaClass.getDeclaredMethod("onAuthenticationSucceeded", type)
                    .apply { isAccessible = true }.invoke(fragment, result)
            }

            val replies = mutableListOf<OperationAuthToken?>()
            val other = target.copy(targetId = "other")
            gate.authorize(target) { replies.add(it) }
            queueSuccess()
            assertTrue(replies.isEmpty())
            android.cancel()
            gate.authorize(other) { replies.add(it) }
            shadowOf(Looper.getMainLooper()).idle()
            assertEquals(listOf(null, null), replies)

            // Only a fresh user action after the old prompt drains can authorize B.
            gate.authorize(other) { replies.add(it) }
            queueSuccess()
            shadowOf(Looper.getMainLooper()).idle()
            assertTrue(gate.consume(checkNotNull(replies.last()), other))
        }
    }
}
