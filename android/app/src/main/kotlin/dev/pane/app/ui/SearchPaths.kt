package dev.pane.app.ui

import dev.pane.app.api.*
import dev.pane.app.protocol.FileVersion
import dev.pane.app.transport.InvalidResponse

internal suspend fun PaneLanApi.findChild(path: SharePath): Entry {
    val name = path.relativePath.substringAfterLast('/')
    visitChildren(path.parent) { if (it.name == name) return it }
    throw MediaVersionMismatchException()
}

// v1 search is recursive, but an entry carries only a basename and an opaque grant. Resolve a
// path only when selected, inside the searched subtree, without guessing from a duplicate name.
internal suspend fun PaneLanApi.locate(root: SharePath, match: Entry): SharePath {
    request { resolveSearchHit(root, match, it) }?.let { return it }
    // Bound all legacy reads together, including pagination in a wide directory.
    var pagesLeft = 512
    val queue = ArrayDeque<SharePath>()
    val seen = mutableSetOf<FileVersion>()
    queue.add(root)
    while (queue.isNotEmpty()) {
        val folder = queue.removeFirst()
        try {
            visitChildren(folder, beforePage = { if (--pagesLeft < 0) throw MediaVersionMismatchException() }) { child ->
                if (child.name == match.name && child.version == match.version && child.directory == match.directory)
                    return folder.child(child.name)
                if (child.directory && seen.add(child.version)) queue.add(folder.child(child.name))
            }
        } catch (e: LanFailure) {
            if (!e.denied || folder == root) throw e
        }
    }
    throw MediaVersionMismatchException()
}

internal suspend fun PaneLanApi.hasCollision(folder: SharePath, items: List<Selection>): Boolean {
    val names = items.map { it.entry.name }.toSortedSet(String.CASE_INSENSITIVE_ORDER)
    visitChildren(folder) { if (it.name in names) return true }
    return false
}

private suspend inline fun PaneLanApi.visitChildren(folder: SharePath, beforePage: () -> Unit = {}, visit: (Entry) -> Unit) {
    var cursor: String? = null
    val seen = mutableSetOf<String?>()
    do {
        if (!seen.add(cursor)) throw InvalidResponse("Repeated cursor")
        beforePage()
        val page = request { browse(folder.shareId, folder.relativePath, cursor, call = it) }
        page.entries.forEach(visit)
        cursor = page.nextCursor
    } while (cursor != null)
}
