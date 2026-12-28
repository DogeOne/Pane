package dev.pane.app

import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontStyle
import androidx.compose.ui.text.font.FontWeight
import com.google.gson.JsonObject
import dev.pane.app.api.*
import dev.pane.app.ui.*
import org.junit.Assert.*
import org.junit.Test
import java.time.Instant

class AgentWorkbenchTest {
    @Test fun orcaWithOnlyDirectProvidersHasNoLaunchChoiceUntilSourceChanges() {
        val providers = legacyProviders.map {
            AgentProviderInfo(it, providerName(it), listOf("direct"), it == "codex", emptyList())
        }
        val overview = AgentsOverview(JsonObject(), RemoteDesktop(false, false, 47984, "", ""),
            emptyList(), emptyList(), orcaAvailable = true,
            workspaces = listOf(AgentWorkspace("orca_wt_123", "main", "Pane", "D:/Pane", "main", "orca", null)),
            providers = providers)
        val saved = AgentOptions("orca", "orca_wt_123", "codex", "old-model", "high")
        val orca = AgentChoices(overview, emptyList(), saved)
        assertEquals("orca_wt_123", orca.selected.workspaceId)
        assertTrue(orca.providers.isEmpty())
        assertNull(orca.provider)
        assertEquals(AgentOptions("orca", "orca_wt_123"), orca.selected)
        assertNull(AgentChoices(overview.copy(providers = emptyList()), emptyList(), saved).provider)

        val direct = orca.selected.copy(source = "direct")
        assertEquals("codex", AgentChoices(overview, emptyList(), direct).selected.provider)
        val orcaOnly = overview.copy(providers = providers.map { it.copy(sources = listOf("orca")) })
        assertNull(AgentChoices(orcaOnly, emptyList(), direct).provider)
        assertEquals(providers, AgentChoices(overview.copy(providers = emptyList()), emptyList(), direct).providers)
    }

    @Test fun markdownBlocksPreserveOrderingMarkersAndFenceWhitespace() {
        val blocks = parseMarkdown("# One\n## Two\n### Three\n\n- first\n* second\n10. tenth\n> quoted\n" +
            "paragraph\nwrap\n```kt\r\n    println(1)\r\n\r\n```\nafter")
        assertEquals(listOf("#", "##", "###", "-", "*", "10.", ">", "", "kt", ""), blocks.map { it.marker })
        assertEquals(List(3) { BlockType.HEADING } + List(3) { BlockType.LIST } +
            listOf(BlockType.QUOTE, BlockType.PARAGRAPH, BlockType.CODE, BlockType.PARAGRAPH), blocks.map { it.type })
        assertEquals("paragraph\nwrap", blocks[7].text)
        assertEquals("    println(1)\n", blocks[8].text)
        assertEquals("after", blocks.last().text)
    }

    @Test fun streamingMarkdownDoesNotDiscardUnfinishedFencesOrMarkers() {
        assertEquals(MarkdownBlock(BlockType.CODE, "a\n  b", "bash"), parseMarkdown("```bash\na\n  b").single())
        assertEquals(MarkdownBlock(BlockType.CODE, ""), parseMarkdown("```").single())
        val inline = markdownInline("**bold** *italic* `**literal**` and *unfinished")
        assertEquals("bold italic **literal** and *unfinished", inline.text)
        val spans = inline.spanStyles
        assertEquals(FontWeight.Bold, spans[0].item.fontWeight)
        assertEquals(FontStyle.Italic, spans[1].item.fontStyle)
        assertEquals(FontFamily.Monospace, spans[2].item.fontFamily)
    }

    @Test fun unifiedDiffDoesNotCountFileHeadersAsChanges() {
        val lines = listOf("--- a/file", "+++ b/file", "@@ -1 +1,2 @@", " unchanged", "-before", "+after", "+")
        assertEquals(listOf(DiffKind.CONTEXT, DiffKind.CONTEXT, DiffKind.HUNK, DiffKind.CONTEXT, DiffKind.REMOVE,
            DiffKind.ADD, DiffKind.ADD), lines.map(::diffKind))
        assertEquals(DiffSummary(2, 1), diffSummary(lines.joinToString("\r\n")))
    }

    private fun session(id: String, status: String, time: Long, source: String = "pane_managed") =
        AgentSession(id, "codex", id, "D:/folder", status, Instant.EPOCH, Instant.ofEpochSecond(time),
            true, source, workspaceId = id)

    @Test fun filtersRunBeforeGroupingAndAttentionAndActivityOutrankRecency() {
        val sessions = listOf(
            session("idle", "idle", 100),
            session("b", "working", 8, "orca_chat"),
            session("a", "running", 10),
            session("wait", "blocked", 1),
            session("read", "done", 99, "orca_terminal"),
            session("other", "completed", 50).copy(workspaceId = "b")
        )
        fun keys(filter: SessionFilter) = groupSessions(sessions, filter).map { it.key }
        assertEquals(listOf("wait", "b", "a", "idle", "read"), keys(SessionFilter.ALL))
        assertEquals(listOf("wait", "a", "b"), keys(SessionFilter.ACTIVE))
        assertEquals(listOf("wait"), keys(SessionFilter.ATTENTION))
        assertEquals(listOf("b", "read"), keys(SessionFilter.ORCA))
        assertEquals(listOf("wait", "a", "idle", "b"), keys(SessionFilter.DIRECT))
        assertEquals(listOf("other", "b"), groupSessions(sessions, SessionFilter.ALL)[1].sessions.map { it.sessionId })
    }

    @Test fun workspacesUseDirectoryThenRepositoryThenGeneralWhenIdIsMissing() {
        val base = session("a", "idle", 2).copy(workspaceId = "", repoName = "repo")
        val groups = groupSessions(listOf(base, base.copy(sessionId = "b"),
            base.copy(cwd = ""), base.copy(cwd = "", repoName = "")), SessionFilter.ALL)
        assertEquals(listOf("D:/folder", "repo", ""), groups.map { it.key })
        assertEquals(2, groups.first().sessions.size)
        assertEquals(listOf("Codex", "Antigravity", "GitHub Copilot", "DeepSeek Harness", "Claude", "Local_dev"),
            listOf("codex", "antigravity", "copilot", "dsh", "claude", "local_dev").map(::providerName))
    }
}
