package dev.pane.app.transfer

import androidx.compose.runtime.mutableStateListOf
import dev.pane.app.api.LanFailure
import dev.pane.app.api.MutationFailure
import dev.pane.app.api.PaneLanApi
import dev.pane.app.api.SharePath
import dev.pane.app.api.UploadCommit
import dev.pane.app.data.LedgerState
import dev.pane.app.transport.HostKeyChangedException
import dev.pane.app.ui.Transfer
import dev.pane.app.ui.transferGroups
import kotlinx.coroutines.*

internal enum class ItemResult { PENDING, COMPLETED, FAILED, UNCERTAIN }

internal class TransferQueue(
    val host: String,
    val folder: SharePath,
    val initial: Transfer,
    private val send: suspend (PaneLanApi, Int, (UploadCommit) -> Unit, (Transfer) -> Unit) -> Unit
) {
    private val results = mutableStateListOf<ItemResult>().apply { repeat(initial.count) { add(ItemResult.PENDING) } }
    private val commits = arrayOfNulls<UploadCommit>(initial.count)
    val uncertain get() = results.toList().count { it == ItemResult.UNCERTAIN }
    val reviewPaths get() = results.toList().mapIndexedNotNull { index, result ->
        if (result == ItemResult.UNCERTAIN) commits[index]?.destination?.relativePath else null
    }
    val completed get() = results.toList().count { it == ItemResult.COMPLETED }
    val failed get() = results.toList().count { it == ItemResult.FAILED }
    val pending get() = results.toList().count { it == ItemResult.PENDING }
    val remaining get() = results.indices.filter { results[it] == ItemResult.FAILED || results[it] == ItemResult.PENDING }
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
                            commits[index] = null
                            send(api, index, { commit ->
                                // Publish before dispatch. Cancellation can bypass the catch and even
                                // race delivery of a successful HTTP response to the coroutine.
                                commits[index] = commit
                                results[index] = ItemResult.UNCERTAIN
                            }, progress)
                            results[index] = ItemResult.COMPLETED
                        } catch (e: Exception) {
                            if (commits[index] == null || e is MutationFailure && !e.uncertain ||
                                e is LanFailure && e.fileIdExpired) results[index] = ItemResult.FAILED
                            ensureActive()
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

    suspend fun checkResults(api: PaneLanApi) {
        job?.join()
        for (index in results.indices) {
            if (results[index] != ItemResult.UNCERTAIN) continue
            results[index] = when (api.uploadStatus(checkNotNull(commits[index]))) {
                LedgerState.SUCCEEDED -> ItemResult.COMPLETED
                LedgerState.FAILED -> ItemResult.FAILED
                else -> ItemResult.UNCERTAIN
            }
        }
    }

    fun stop() { job?.cancel() }
}
