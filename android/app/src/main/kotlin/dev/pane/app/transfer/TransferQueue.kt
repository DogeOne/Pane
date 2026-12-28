package dev.pane.app.transfer

import dev.pane.app.api.LanFailure
import dev.pane.app.api.PaneLanApi
import dev.pane.app.api.SharePath
import dev.pane.app.transport.HostKeyChangedException
import dev.pane.app.ui.Transfer
import dev.pane.app.ui.transferGroups
import kotlinx.coroutines.*

internal enum class ItemResult { PENDING, COMPLETED, FAILED }

internal class TransferQueue(
    val host: String,
    val folder: SharePath,
    val initial: Transfer,
    val send: suspend (PaneLanApi, Int, (Transfer) -> Unit) -> Unit
) {
    private val results = MutableList(initial.count) { ItemResult.PENDING }
    val completed get() = results.count { it == ItemResult.COMPLETED }
    val failed get() = results.count { it == ItemResult.FAILED }
    val pending get() = results.count { it == ItemResult.PENDING }
    val remaining get() = results.indices.filter { results[it] != ItemResult.COMPLETED }
    private var job: Job? = null

    // Only the transport coroutine writes the item ledger. Each run joins the previous
    // writer, including its finally blocks, before computing the retry indices.
    fun start(scope: CoroutineScope, connect: () -> PaneLanApi, progress: (Transfer) -> Unit,
              finished: (Exception?) -> Unit) {
        val previous = job
        job = scope.launch {
            previous?.join()
            var problem: Exception? = null
            try {
                withContext(Dispatchers.IO) {
                    val indices = remaining
                    transferGroups(indices.size, connect) { api, position ->
                        val index = indices[position]
                        try {
                            send(api, index, progress)
                            results[index] = ItemResult.COMPLETED
                        } catch (e: Exception) {
                            ensureActive()
                            results[index] = ItemResult.FAILED
                            problem = e
                            if (e is HostKeyChangedException || e is LanFailure && (e.status == 401 ||
                                    e.status == 403 && !e.denied)) throw e
                            api.requireActive()
                        }
                    }
                }
            } catch (e: Exception) {
                ensureActive()
                problem = e
            }
            ensureActive()
            finished(problem)
        }
    }

    fun stop() { job?.cancel() }
}
