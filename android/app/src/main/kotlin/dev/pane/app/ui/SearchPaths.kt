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
    val queue = ArrayDeque<SharePath>()
    val seen = mutableSetOf<FileVersion>()
    queue.add(root)
    while (queue.isNotEmpty()) {
        val folder = queue.removeFirst()
        try {
            visitChildren(folder) { child ->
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

private suspend inline fun PaneLanApi.visitChildren(folder: SharePath, visit: (Entry) -> Unit) {
    var cursor: String? = null
    val seen = mutableSetOf<String?>()
    do {
        if (!seen.add(cursor)) throw InvalidResponse("Repeated cursor")
        val page = request { browse(folder.shareId, folder.relativePath, cursor, call = it) }
        page.entries.forEach(visit)
        cursor = page.nextCursor
    } while (cursor != null)
}
