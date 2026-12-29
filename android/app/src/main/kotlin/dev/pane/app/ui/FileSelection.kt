package dev.pane.app.ui

import dev.pane.app.R
import dev.pane.app.api.Entry
import dev.pane.app.api.Organize
import dev.pane.app.api.SharePath

/** Keys are exact paths. Renewed grants do not change an ordinary folder selection. */
internal class FileSelection(private val byPath: Map<SharePath, Selection> = emptyMap()) {
    val items = byPath.values.toList()
    val files = items.filterNot { it.entry.directory }
    private val searchGrants = items.associateBy { it.entry.fileId }

    fun contains(entry: Entry, directory: SharePath, search: Boolean): Boolean {
        // Recursive results can have identical basenames. Never infer their parent from the query.
        val selected = if (search) searchGrants[entry.fileId] else byPath[directory.child(entry.name)]
        return selected != null && selected.entry.sameSnapshot(entry)
    }

    private fun Entry.sameSnapshot(other: Entry) =
        name == other.name && directory == other.directory && version == other.version

    fun toggle(item: Selection) = if (byPath[item.path]?.entry?.sameSnapshot(item.entry) == true)
        FileSelection(byPath - item.path) else plus(listOf(item))

    fun plus(loaded: List<Selection>) = FileSelection(byPath + loaded.associateBy { it.path })

    fun moveError(folder: SharePath): UiMessage? {
        if (items.any { it.containsDestination(folder) }) return UiMessage(R.string.invalid_folder_move)
        if (items.any { it.path.parent == folder }) return UiMessage(R.string.same_destination)
        if (items.map { it.entry.name }.toSortedSet(String.CASE_INSENSITIVE_ORDER).size != items.size)
            return UiMessage(R.string.batch_collision)
        return null
    }

    fun canMoveTo(state: LanState, folder: SharePath) = state.destination?.operation == Organize.MOVE &&
        state.shares.any { it.id == folder.shareId && it.browse && it.organize }
}

internal data class BatchResult(val succeeded: Int, val failed: Int, val uncertain: Int)
