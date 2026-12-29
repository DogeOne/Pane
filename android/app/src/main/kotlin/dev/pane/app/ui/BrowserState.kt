package dev.pane.app.ui

import dev.pane.app.api.*
import dev.pane.app.data.PlaybackProgressEntity
import dev.pane.app.player.Movie

internal fun Share.canResume(item: PlaybackProgressEntity) = id == item.shareId && browse && stat && preview

// Keep the PC's page order, including natural numeric ordering. Search hits may span folders.
internal fun LanState.audioQueue(host: String): List<Movie> {
    if (screen != Screen.FOLDER || query != null || share == null) return emptyList()
    return entries.filter { it.kind == FileKind.AUDIO }.map {
        Movie(host, share.id, directory.child(it.name).relativePath, it.version, 0, audioOnly = true)
    }
}

internal enum class ViewMode { LIST, GRID }
internal data class ScrollPosition(val firstVisibleItemIndex: Int = 0, val firstVisibleItemScrollOffset: Int = 0)

// A folder keeps both anchors across refreshes. Navigation and new sorts own separate memories.
internal class ScrollMemory {
    private val positions = mutableMapOf<ViewMode, ScrollPosition>()
    operator fun get(mode: ViewMode) = positions[mode] ?: ScrollPosition()
    operator fun set(mode: ViewMode, position: ScrollPosition) { positions[mode] = position }
}

internal data class FolderKey(val shareId: String?, val path: String = "")
internal data class FolderSnapshot(
    val entries: List<Entry>, val nextCursor: String?, val sortBy: SortBy, val sortOrder: SortOrder,
    val scroll: ScrollMemory, val shares: List<Share>, val viewMode: ViewMode, val pages: Int,
    val cursorStale: Boolean, val invalidated: Boolean = false
) {
    constructor(state: LanState) : this(state.entries, state.nextCursor, state.sortBy, state.sortOrder,
        state.scroll, state.shares, state.viewMode, state.pages, state.cursorStale)

    fun restore(state: LanState, share: Share?, path: String) = state.copy(
        screen = if (share == null) Screen.SHARES else Screen.FOLDER,
        share = share, path = path, entries = entries, nextCursor = nextCursor, shares = shares,
        query = null, searchOpen = false, pages = pages, selection = null, multi = null, cursorStale = cursorStale,
        sortBy = sortBy, sortOrder = sortOrder, scroll = scroll, viewMode = viewMode, message = null, image = null
    )
}

/** Keep the active path back to Shares intact. Only inactive branches compete for the LRU budget. */
internal class FolderHistory(private val maxInactive: Int = 16) {
    private val snapshots = LinkedHashMap<FolderKey, FolderSnapshot>(16, .75f, true)

    fun clear() = snapshots.clear()
    operator fun contains(key: FolderKey) = snapshots.containsKey(key)

    fun save(state: LanState) {
        if (state.query != null) return
        val active = FolderKey(state.share?.id, state.path)
        snapshots[active] = FolderSnapshot(state)
        trim(active)
    }

    fun visit(key: FolderKey): FolderSnapshot? = snapshots[key]?.also { trim(key) }

    fun invalidate(directory: SharePath) {
        val key = FolderKey(directory.shareId, directory.relativePath)
        val previous = snapshots[key] ?: return
        snapshots[key] = previous.copy(entries = emptyList(), nextCursor = null, invalidated = true)
    }

    fun forgetTree(directory: SharePath) {
        snapshots.keys.removeAll { key ->
            key.shareId == directory.shareId && (key.path == directory.relativePath ||
                key.path.startsWith(directory.relativePath + "/"))
        }
    }

    private fun trim(active: FolderKey) {
        if (snapshots.size <= maxInactive) return
        fun pinned(key: FolderKey) = key.shareId == null || (key.shareId == active.shareId &&
            (key.path.isEmpty() || key.path == active.path || active.path.startsWith(key.path + "/")))

        var excess = snapshots.keys.count { !pinned(it) } - maxInactive
        val oldest = snapshots.keys.iterator()
        while (excess > 0 && oldest.hasNext()) {
            if (!pinned(oldest.next())) {
                oldest.remove()
                excess--
            }
        }
    }
}

internal val Entry.extension get() = name.substringAfterLast('.', "").lowercase()
private val images = setOf("jpg", "jpeg", "png", "webp", "gif", "bmp", "heic", "heif", "avif")
private val videos = setOf("mp4", "mkv", "mov", "webm", "avi", "mpeg", "mpg", "m2ts", "mts", "wmv",
    "flv", "m4v", "3gp", "3g2", "vob", "asf", "rm", "rmvb", "ogv", "divx", "mxf", "f4v")
internal val Entry.isImage get() = !directory && extension in images
internal val Entry.isVideo get() = !directory && extension in videos

/** The PC owns page boundaries. This fallback also sorts unpaginated share names. */
internal class WindowsNaturalComparator(
    private val by: SortBy = SortBy.NAME, private val order: SortOrder = SortOrder.ASC
) : Comparator<Entry> {
    override fun compare(a: Entry, b: Entry): Int {
        if (a.directory != b.directory) return if (a.directory) -1 else 1
        val primary = when (by) {
            SortBy.NAME -> 0
            SortBy.MODIFIED -> a.version.mtimeUnixNano.compareTo(b.version.mtimeUnixNano)
            SortBy.SIZE -> if (a.directory) 0 else a.version.size.compareTo(b.version.size)
            SortBy.TYPE -> if (a.directory) 0 else compareNames(a.extension, b.extension)
        }
        val result = if (primary != 0) primary else compareNames(a.name, b.name)
        return if (order == SortOrder.ASC) result else -result
    }

    companion object {
        // Compare significant digits, never parse an arbitrarily long run into a Long.
        fun compareNames(a: String, b: String): Int {
            var i = 0
            var j = 0
            while (i < a.length && j < b.length) {
                if (a[i] in '0'..'9' && b[j] in '0'..'9') {
                    val startA = i
                    val startB = j
                    while (i < a.length && a[i] in '0'..'9') i++
                    while (j < b.length && b[j] in '0'..'9') j++
                    val left = a.substring(startA, i).trimStart('0')
                    val right = b.substring(startB, j).trimStart('0')
                    if (left.length != right.length) return left.length.compareTo(right.length)
                    if (left != right) return left.compareTo(right)
                } else {
                    val diff = a[i++].lowercaseChar().compareTo(b[j++].lowercaseChar())
                    if (diff != 0) return diff
                }
            }
            return (a.length - i).compareTo(b.length - j)
        }
    }
}
