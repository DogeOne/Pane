package dev.pane.app.remote

import com.google.gson.JsonArray
import com.google.gson.JsonObject
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.withTimeoutOrNull

private val relativeRange = -2000..2000
private val wheelRange = -2400..2400

sealed class RemoteInput(private val kind: String) {
    data class Move(val point: VideoPoint) : RemoteInput("mouse_move")
    data class Relative(val dx: Int, val dy: Int) : RemoteInput("mouse_move_rel") {
        init { require(dx in relativeRange && dy in relativeRange) }
    }
    data class Button(val button: String, val action: String, val point: VideoPoint? = null) : RemoteInput("mouse_button") {
        init {
            require(button in setOf("left", "right", "middle"))
            require(action in setOf("down", "up", "click", "dblclick"))
        }
    }
    class Wheel(dy: Int, dx: Int = 0, val point: VideoPoint? = null) : RemoteInput("mouse_wheel") {
        val dy = dy.coerceIn(wheelRange)
        val dx = dx.coerceIn(wheelRange)
    }
    data class Key(val vk: Int, val modifiers: Set<String> = emptySet(), val action: String = "tap") : RemoteInput("key") {
        init {
            require(allowed(vk, modifiers) && action in setOf("down", "up", "tap"))
        }

        companion object {
            private val supported = setOf("ctrl", "alt", "shift", "win")
            private fun allowed(vk: Int, modifiers: Set<String>) =
                vk in 1..254 && supported.containsAll(modifiers) &&
                    !(vk == 0x2e && "ctrl" in modifiers && "alt" in modifiers)

            fun tapOrNull(vk: Int, modifiers: Set<String>): Key? =
                if (allowed(vk, modifiers)) Key(vk, modifiers) else null
        }
    }
    data class Text(val text: String) : RemoteInput("text") {
        init { require(allowed(text)) }

        companion object {
            fun allowed(text: String) = text.length in 1..512 && '\u0000' !in text
        }
    }

    fun json() = JsonObject().also { out ->
        out.addProperty("kind", kind)
        fun position(p: VideoPoint) {
            out.addProperty("x", p.x)
            out.addProperty("y", p.y)
        }
        fun delta(dx: Int, dy: Int) {
            out.addProperty("dx", dx)
            out.addProperty("dy", dy)
        }
        when (this) {
            is Move -> position(point)
            is Relative -> delta(dx, dy)
            is Wheel -> delta(dx, dy)
            is Button -> {
                out.addProperty("button", button)
                out.addProperty("action", action)
                point?.let(::position)
            }
            is Key -> {
                out.addProperty("vk", vk)
                out.addProperty("action", action)
                if (modifiers.isNotEmpty()) out.add("modifiers", JsonArray().apply { modifiers.forEach { add(it) } })
            }
            is Text -> out.addProperty("text", text)
        }
    }
}

/** Main-thread queue. A single sender preserves down/move/up order even when an HTTP call stalls. */
internal class RemoteInputBatcher(private val nanoTime: () -> Long = System::nanoTime) {
    private val pending = ArrayDeque<RemoteInput>()
    private val wake = Channel<Unit>(Channel.CONFLATED)

    fun offer(event: RemoteInput): Boolean {
        val last = pending.lastOrNull()
        when {
            last is RemoteInput.Move && event is RemoteInput.Move -> pending[pending.lastIndex] = event
            // Preserve both axes. Start a new event if either sum would exceed the PC's limit.
            last is RemoteInput.Relative && event is RemoteInput.Relative &&
                last.dx + event.dx in relativeRange && last.dy + event.dy in relativeRange ->
                pending[pending.lastIndex] = RemoteInput.Relative(last.dx + event.dx, last.dy + event.dy)
            pending.size >= 256 -> return false // End a stalled session instead of losing a button-up.
            else -> pending.addLast(event)
        }
        if (last == null || event.urgent) wake.trySend(Unit)
        return true
    }

    private val RemoteInput.urgent get() = this !is RemoteInput.Move && this !is RemoteInput.Relative

    // Only explicit downs persist. Clicks and taps end in an up, and the PC restores
    // any temporary chord modifiers without releasing independently held keys.
    private class Held {
        private val buttons = mutableSetOf<String>()
        private val keys = mutableSetOf<Int>()
        val any get() = buttons.isNotEmpty() || keys.isNotEmpty()

        fun track(event: RemoteInput) {
            when (event) {
                is RemoteInput.Button -> if (event.action == "down") buttons.add(event.button) else buttons.remove(event.button)
                is RemoteInput.Key -> if (event.action == "down") keys.add(event.vk) else keys.remove(event.vk)
                else -> Unit
            }
        }
    }

    /** An empty batch renews the lease. Use the same sender so a renewal can never overtake an up. */
    suspend fun sendBatches(holdLeaseMs: Int = 0, send: suspend (List<RemoteInput>) -> Unit) {
        val held = if (holdLeaseMs > 0) Held() else null
        val interval = (holdLeaseMs / 2L).coerceAtLeast(1)
        var sentAt = 0L
        try {
            while (true) {
                while (pending.isEmpty()) {
                    if (held?.any == true) {
                        val wait = interval - (nanoTime() - sentAt) / 1_000_000
                        // A stale wake never renews the lease or resets its deadline.
                        // A release queued at the timeout boundary takes priority.
                        if (withTimeoutOrNull(wait) { wake.receive() } == null && pending.isEmpty()) {
                            sentAt = nanoTime()
                            send(emptyList())
                            continue
                        }
                    } else wake.receive()
                    if (pending.isNotEmpty()) sentAt = nanoTime()
                }
                wake.tryReceive()
                val remaining = 12L - (nanoTime() - sentAt) / 1_000_000
                if (remaining > 0 && pending.none { it.urgent }) withTimeoutOrNull(remaining) { wake.receive() }
                // Back-to-back urgent offers can both resume the wait and leave a buffered wake.
                wake.tryReceive()
                // T43 accepts x/y on moves and buttons only. Keep a positioned wheel's
                // absolute move and wheel together even at the 64-event boundary.
                val batch = buildList {
                    while (pending.isNotEmpty() && size < 64) {
                        val wheel = pending.first() as? RemoteInput.Wheel
                        if (wheel?.point != null) {
                            if (size == 63) break
                            add(RemoteInput.Move(wheel.point))
                        }
                        add(pending.removeFirst())
                    }
                }
                if (batch.isEmpty()) continue
                sentAt = nanoTime()
                send(batch)
                if (held != null) batch.forEach(held::track)
            }
        } finally {
            pending.clear()
        }
    }
}
