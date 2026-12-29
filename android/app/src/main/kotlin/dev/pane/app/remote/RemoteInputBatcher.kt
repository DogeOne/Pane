package dev.pane.app.remote

import com.google.gson.JsonArray
import com.google.gson.JsonObject
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.withTimeoutOrNull

sealed class RemoteInput(private val kind: String) {
    data class Move(val point: VideoPoint) : RemoteInput("mouse_move")
    data class Relative(val dx: Int, val dy: Int) : RemoteInput("mouse_move_rel")
    data class Button(val button: String, val action: String, val point: VideoPoint? = null) : RemoteInput("mouse_button") {
        init {
            require(button in setOf("left", "right", "middle"))
            require(action in setOf("down", "up", "click", "dblclick"))
        }
    }
    data class Wheel(val dy: Int, val dx: Int = 0) : RemoteInput("mouse_wheel")
    data class Key(val vk: Int, val modifiers: Set<String> = emptySet(), val action: String = "tap") : RemoteInput("key") {
        init {
            require(vk in 1..255 && action in setOf("down", "up", "tap"))
            require(modifiers.all { it in setOf("ctrl", "alt", "shift", "win") })
        }
    }
    data class Text(val text: String) : RemoteInput("text") {
        init { require(text.length in 1..512) }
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
internal class RemoteInputBatcher {
    private val pending = ArrayDeque<RemoteInput>()
    private val wake = Channel<Unit>(Channel.CONFLATED)

    fun offer(event: RemoteInput): Boolean {
        val last = pending.lastOrNull()
        when {
            last is RemoteInput.Move && event is RemoteInput.Move -> pending[pending.lastIndex] = event
            last is RemoteInput.Relative && event is RemoteInput.Relative -> {
                fun sum(a: Int, b: Int) = (a.toLong() + b).coerceIn(-32767, 32767).toInt()
                pending[pending.lastIndex] = RemoteInput.Relative(sum(last.dx, event.dx), sum(last.dy, event.dy))
            }
            pending.size >= 256 -> return false // End a stalled session instead of losing a button-up.
            else -> pending.addLast(event)
        }
        if (last == null || event.urgent) wake.trySend(Unit)
        return true
    }

    private val RemoteInput.urgent get() = this !is RemoteInput.Move && this !is RemoteInput.Relative

    suspend fun sendBatches(send: suspend (List<RemoteInput>) -> Unit) {
        while (true) {
            if (pending.isEmpty()) wake.receive()
            wake.tryReceive()
            if (pending.none { it.urgent }) withTimeoutOrNull(20L) { wake.receive() }
            // Keep even heavily escaped Unicode text within the control request size limit.
            val batch = buildList {
                while (pending.isNotEmpty() && size < 64) {
                    val event = pending.removeFirst()
                    add(event)
                    if (event is RemoteInput.Text) break
                }
            }
            send(batch)
        }
    }
}
