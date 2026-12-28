package dev.pane.app

import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationAuthToken
import dev.pane.app.auth.OperationType
import dev.pane.app.auth.Policy
import dev.pane.app.auth.Prompt
import dev.pane.app.auth.Target
import dev.pane.app.data.AppLockMode
import dev.pane.app.data.SecurityPreferences
import dev.pane.app.data.SecuritySettings
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class SecurityPreferencesTest {
    private val preferences get() = SecurityPreferences(RuntimeEnvironment.getApplication())
    private var now = 1000L
    private var accept = true
    private val prompts = mutableListOf<Target?>()
    private val prompt = Prompt { target, policy, done ->
        assertEquals(Policy.STRONG, policy)
        prompts.add(target)
        done(accept)
    }
    private val gate = AuthGate(prompt, { now }, requireUnlock = false)

    @Test fun defaultsAndRoundTripAcrossInstances() {
        assertEquals(AppLockMode.OFF, preferences.read().appLockMode)
        assertFalse(preferences.read().blockScreenshots)
        val next = SecuritySettings(AppLockMode.AFTER_30_MIN, blockScreenshots = true)
        preferences.update(next, gate) { assertTrue(it) }
        assertEquals(next, preferences.read())
        assertTrue(prompts.isEmpty())
    }

    @Test fun openSessionStillRequiresFreshSingleUseOperationTokens() {
        assertFalse(gate.locked)
        gate.unlock { assertTrue(it) }
        assertTrue(prompts.isEmpty())
        for (type in OperationType.entries) {
            val target = Target(type, "test", "a".repeat(64))
            fun issue(): OperationAuthToken {
                var token: OperationAuthToken? = null
                gate.authorize(target) { token = it }
                return checkNotNull(token)
            }
            val first = issue()
            gate.background()
            assertFalse(gate.locked)
            gate.authorize(target) { assertNull(it) }
            gate.foreground()
            assertFalse(gate.consume(first, target))
            val second = issue()
            assertTrue(gate.consume(second, target))
            assertFalse(gate.consume(second, target))
            assertEquals(listOf(target, target), prompts.takeLast(2))
        }
        gate.background()
        now += 3_600_000
        gate.foreground()
        assertFalse(gate.locked)
    }

    @Test fun enabledModesLockAtTheirExactDeadlines() {
        for ((mode, deadline) in mapOf(AppLockMode.ALWAYS to 0L, AppLockMode.AFTER_5_MIN to 300_000L,
            AppLockMode.AFTER_30_MIN to 1_800_000L)) {
            val gate = AuthGate(prompt, { now }, autoLockMs = checkNotNull(mode.timeoutMs))
            assertTrue(gate.locked)
            gate.unlock { assertTrue(it) }
            if (deadline > 0) {
                gate.background()
                now += deadline - 1
                gate.foreground()
                assertFalse(gate.locked)
            }
            gate.background()
            if (mode == AppLockMode.ALWAYS) assertTrue(gate.locked)
            now += deadline
            gate.foreground()
            assertTrue(gate.locked)
        }
    }

    @Test fun onlyRelaxingProtectionRequiresStrongConfirmationBoundToTheChange() {
        fun change(mode: AppLockMode, block: Boolean, shouldPrompt: Boolean) {
            val before = preferences.read()
            val next = SecuritySettings(mode, block)
            val count = prompts.size
            val allowed = !shouldPrompt || accept
            var applied: Boolean? = null
            preferences.update(next, gate) { applied = it }
            assertEquals(allowed, applied)
            assertEquals(if (allowed) next else before, preferences.read())
            assertEquals(count + (if (shouldPrompt) 1 else 0), prompts.size)
            if (shouldPrompt) assertEquals(OperationType.REDUCE_SECURITY_LEVEL, prompts.last()?.operationType)
        }
        accept = false
        change(AppLockMode.AFTER_5_MIN, false, false)
        change(AppLockMode.AFTER_5_MIN, true, false)
        change(AppLockMode.AFTER_30_MIN, true, true)
        change(AppLockMode.ALWAYS, true, false)
        change(AppLockMode.OFF, true, true)
        change(AppLockMode.ALWAYS, false, true)
        assertEquals(3, prompts.map { it?.targetDigest }.distinct().size)
        accept = true
        change(AppLockMode.AFTER_5_MIN, true, true)
        change(AppLockMode.AFTER_30_MIN, true, true)
        change(AppLockMode.OFF, true, true)
        change(AppLockMode.OFF, false, true)
    }

    @Test fun delayedConfirmationCannotOverwriteAnotherChangeOrCrossBackground() {
        lateinit var confirm: (Boolean) -> Unit
        val delayed = AuthGate(Prompt { _, _, done -> confirm = done }, { now }, requireUnlock = false)
        val strict = SecuritySettings(AppLockMode.ALWAYS)
        preferences.update(strict, delayed) { assertTrue(it) }
        preferences.update(SecuritySettings(), delayed) { assertFalse(it) }
        val tighter = strict.copy(blockScreenshots = true)
        preferences.update(tighter, delayed) { assertTrue(it) }
        confirm(true)
        assertEquals(tighter, preferences.read())
        preferences.update(strict, delayed) { fail("Backgrounded prompt must be discarded") }
        delayed.background()
        delayed.foreground()
        confirm(true)
        assertEquals(tighter, preferences.read())
    }
}
