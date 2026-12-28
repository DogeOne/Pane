package dev.pane.app

import dev.pane.app.auth.*
import dev.pane.app.auth.Target
import org.junit.Assert.*
import org.junit.Test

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
        assertFalse(gate.consume(issue(), target.copy(operationType = OperationType.AGENT_APPROVAL)))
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
}
