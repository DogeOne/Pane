package dev.pane.app.auth

import dev.pane.app.protocol.pinFormat

enum class OperationType { DELETE_FILE, AGENT_APPROVAL, AGENT_REJECTION, REMOTE_CONTROL, REDUCE_SECURITY_LEVEL }
enum class Policy { STRONG, STRONG_OR_CREDENTIAL }

data class Target(val operationType: OperationType, val targetId: String, val targetDigest: String) {
    init { require(targetId.isNotBlank() && targetDigest.matches(pinFormat)) }
}

class OperationAuthToken internal constructor(val target: Target, val expiresAt: Long)

fun interface Prompt {
    fun authenticate(target: Target?, policy: Policy, result: (Boolean) -> Unit)
}

/** One outstanding prompt and one disposable capability. Use elapsed realtime including sleep. */
class AuthGate(
    private val prompt: Prompt,
    private val nowMs: () -> Long,
    autoLockMs: Long = 30_000,
    private val openPolicy: Policy = Policy.STRONG,
    requireUnlock: Boolean = true
) {
    init { require(autoLockMs >= 0) }
    private var timeoutMs = autoLockMs.takeIf { requireUnlock }
    @Volatile var locked = requireUnlock
        private set
    private var backgroundAt: Long? = null
    private var current: OperationAuthToken? = null
    private var pending: Any? = null

    /** Changes apply to the next background interval. Settings cannot open a locked session. */
    @Synchronized internal fun updateLockTimeout(value: Long?) {
        check(!locked && backgroundAt == null)
        require(value == null || value >= 0)
        timeoutMs = value
    }

    @Synchronized fun background() {
        backgroundAt = backgroundAt ?: nowMs()
        if (timeoutMs == 0L) locked = true
        current = null
        pending = null
    }

    @Synchronized fun foreground() {
        val timeout = timeoutMs
        backgroundAt?.let { if (timeout != null && nowMs() - it !in 0 until timeout) locked = true }
        backgroundAt = null
    }

    fun unlock(result: (Boolean) -> Unit) = unlock(openPolicy, result)

    @Synchronized internal fun unlock(policy: Policy, result: (Boolean) -> Unit) {
        if (timeoutMs == null) result(backgroundAt == null)
        else request(null, policy, result)
    }

    fun authorize(target: Target, result: (OperationAuthToken?) -> Unit) {
        request(target, Policy.STRONG) { ok -> result(if (ok) current else null) }
    }

    @Synchronized private fun request(target: Target?, policy: Policy, result: (Boolean) -> Unit) {
        if (backgroundAt != null || pending != null || (target != null && locked)) return result(false)
        current = null
        val ticket = Any()
        pending = ticket
        prompt.authenticate(target, policy) { success ->
            synchronized(this) {
                if (pending !== ticket) return@synchronized
                pending = null
                if (target == null) locked = !success
                else if (success) current = OperationAuthToken(target, Math.addExact(nowMs(), 15_000))
                result(success)
            }
        }
    }

    @Synchronized fun consume(token: OperationAuthToken, target: Target): Boolean {
        if (token !== current) return false
        current = null
        return !locked && backgroundAt == null && token.target == target && nowMs() < token.expiresAt
    }
}
