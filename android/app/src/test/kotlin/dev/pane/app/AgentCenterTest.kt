package dev.pane.app

import android.content.ActivityNotFoundException
import android.content.ComponentName
import android.content.ContextWrapper
import android.content.Intent
import android.content.IntentFilter
import android.os.Looper
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.snapshots.Snapshot
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.layout.boundsInWindow
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.node.RootForTest
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.semantics.SemanticsActions
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getAllSemanticsNodes
import androidx.compose.ui.semantics.getOrNull
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.api.*
import dev.pane.app.auth.*
import dev.pane.app.auth.Target
import dev.pane.app.data.*
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.BusinessClient
import dev.pane.app.transport.InvalidResponse
import dev.pane.app.transport.MediaCall
import dev.pane.app.ui.*
import kotlinx.coroutines.runBlocking
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.junit.*
import org.junit.Assert.*
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.shadows.ShadowChoreographer
import org.robolectric.shadows.ShadowToast
import java.net.InetAddress
import java.time.Duration
import java.time.Instant
import java.util.UUID
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class AgentCenterTest {
    private val app = RuntimeEnvironment.getApplication()
    private val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
    private val repo = PaneRepository(db, testProtector()) { 100L }
    private val server = MockWebServer()
    private val store = ViewModelStore()
    private val main get() = shadowOf(Looper.getMainLooper())
    private lateinit var guard: DirectPathGuard
    private lateinit var business: BusinessClient
    private lateinit var api: PaneLanApi
    private lateinit var vm: LanViewModel
    private val at = "2026-12-27T13:00:00.123456789Z"
    private val expires = Instant.now().plusSeconds(300).toString()
    private val approval = """{"approvalId":"permit","sessionId":"sid","provider":"codex","summary":"Action","detail":"Scope","createdAt":"$at","expiresAt":"$expires"}"""
    private val remote = """{"sunshineInstalled":true,"sunshineRunning":false,"sunshinePort":47984,"hostAddress":"192.168.8.106","moonlightUri":"moonlight://192.168.8.106"}"""
    private val caps = """{"kind":"capabilities","codex":{"version":"1.0.0","limitations":""},"antigravity":{}}"""
    private val prompts = mutableListOf<Pair<Target, Policy>>()
    private var accept = true
    private val gate = AuthGate(Prompt { target, policy, done ->
        if (target != null) prompts.add(target to policy)
        done(accept)
    }, { 0L }, openPolicy = Policy.STRONG_OR_CREDENTIAL)

    @Before fun start() {
        val host = DeviceIdentity.generate()
        repo.paired("pc", "PC", host.pin, "192.168.8.106:44772", ByteArray(32))
        server.useHttps(serverTls(host, repo.identity))
        server.requireClientAuth()
        server.start(InetAddress.getByName("127.0.0.1"), 0)
        guard = loopbackGuard(server.port)
        business = BusinessClient.connect(repo, "pc", guard) {}
        api = PaneLanApi(business)
        gate.unlock { assertTrue(it) }
    }

    @After fun close() {
        store.clear()
        api.close()
        guard.close()
        server.close()
        db.close()
    }

    private fun session(status: String = "idle", desktop: Boolean = false): String {
        val source = if (desktop) "cli_discovered" else "pane_managed"
        val id = if (desktop) "desktop" else "sid"
        return """{"sessionId":"$id","provider":"codex","title":"Test","cwd":"D:/work","status":"$status","createdAt":"$at","updatedAt":"$at","writable":${!desktop},"source":"$source"}"""
    }

    private fun overview(pending: String = "") =
        """{"capabilities":$caps,"remoteDesktop":$remote,"sessions":[${session()},${session(desktop = true)}],"pendingApprovals":[$pending]}"""

    private fun detail(status: String, pending: String = "", desktop: Boolean = false): String {
        val messages = if (desktop) "" else listOf("user", "assistant", "system", "tool").joinToString(",") {
            """{"id":"m_$it","role":"$it","text":"example","createdAt":"$at"}"""
        }
        return """{"session":${session(status, desktop)},"messages":[$messages],"pendingApprovals":[$pending]}"""
    }

    private fun json(text: String) = Wire.parse(text.encodeToByteArray()).asJsonObject
    private fun body(text: String) = MockResponse.Builder().body(text).build()
    private fun take(path: String, method: String = "POST"): JsonObject {
        val request = checkNotNull(server.takeRequest(3, TimeUnit.SECONDS))
        assertEquals("/v1/$path", request.target)
        assertEquals(method, request.method)
        if (method == "GET") return JsonObject()
        val bytes = request.body!!.toByteArray()
        val value = Wire.parse(bytes).asJsonObject
        assertArrayEquals(Wire.canonical(value), bytes)
        return value
    }

    @Test fun allAgentRoutesUsePlainJsonAndBindIdsDecisionsAndUniqueKeys() {
        server.enqueue(body(overview(approval)))
        server.enqueue(body(detail("waiting_approval", approval)))
        server.enqueue(body(session("running")))
        server.enqueue(body(session("running")))
        server.enqueue(body(session("interrupting")))
        server.enqueue(body("""{"approvalId":"permit","status":"approved"}"""))
        server.enqueue(body("""{"approvalId":"other","status":"rejected"}"""))
        val summary = api.agentsOverview()
        assertEquals(listOf(true, false), summary.sessions.map { it.writable })
        assertFalse(summary.orcaAvailable)
        assertTrue(summary.providers.isEmpty() && summary.workspaces.isEmpty())
        assertFalse(summary.supportsOptions)
        assertFalse(summary.sessions.first().resumable)
        assertEquals("", summary.sessions.first().workspaceId)
        assertEquals(47984, summary.remoteDesktop.sunshinePort)
        take("agents/overview", "GET")
        val result = api.agentSession("sid")
        assertEquals(summary.pendingApprovals, result.pendingApprovals)
        assertEquals(listOf("user", "assistant", "system", "tool"), result.messages.map { it.role })
        assertTrue(result.session.isActive)
        assertEquals(listOf("text", "text", "system", "tool"), result.messages.map { it.kind })
        take("agents/session?sessionId=sid", "GET")

        val ids = mutableSetOf<UUID>()
        fun keyed(route: String, vararg args: String): JsonObject {
            val fields = take(route)
            fields.exactly("idempotencyKey", *args)
            assertTrue(ids.add(UUID.fromString(fields.string("idempotencyKey"))))
            return fields
        }
        assertTrue(api.createAgentSession("codex", "Title", "D:/work", "开始").isActive)
        val create = keyed("agents/session/create", "provider", "title", "cwd", "prompt")
        assertEquals("codex", create.string("provider"))
        assertEquals("Title", create.string("title"))
        assertEquals("D:/work", create.string("cwd"))
        assertEquals("开始", create.string("prompt"))
        assertTrue(api.sendAgentMessage("sid", "continue").writable)
        val send = keyed("agents/session/send", "sessionId", "message")
        assertEquals("sid", send.string("sessionId"))
        assertEquals("continue", send.string("message"))
        assertEquals("interrupting", api.interruptAgentSession("sid").status)
        assertEquals(json("""{"sessionId":"sid"}"""), take("agents/session/interrupt"))

        fun token(id: String, decision: String = "approve"): OperationAuthToken {
            var issued: OperationAuthToken? = null
            gate.authorize(api.approvalTarget(id, decision)) { issued = it }
            return checkNotNull(issued)
        }
        assertThrows(IllegalStateException::class.java) { api.decideAgentApproval("permit", "approve") }
        val raw = json("""{"approvalId":"permit","decision":"approve","idempotencyKey":"key"}""")
        assertThrows(IllegalStateException::class.java) { business.post("agents/approval/decide", raw) }
        assertThrows(IllegalStateException::class.java) { api.decideAgentApproval("permit", "approve", gate, token("other")) }
        assertEquals(5, server.requestCount)
        val once = token("permit")
        assertEquals(Policy.STRONG, prompts.last().second)
        assertEquals(OperationType.AGENT_APPROVAL, once.target.operationType)
        assertEquals("permit", once.target.targetId)
        assertEquals("approved", api.decideAgentApproval("permit", "approve", gate, once).status)
        assertThrows(IllegalStateException::class.java) { api.decideAgentApproval("permit", "approve", gate, once) }
        assertThrows(IllegalStateException::class.java) { api.decideAgentApproval("other", "reject") }
        assertThrows(IllegalStateException::class.java) { api.decideAgentApproval("other", "reject", gate, token("other")) }
        assertEquals("rejected", api.decideAgentApproval("other", "reject", gate, token("other", "reject")).status)
        assertEquals(OperationType.AGENT_REJECTION, prompts.last().first.operationType)
        for ((id, choice) in listOf("permit" to "approve", "other" to "reject")) {
            val decision = keyed("agents/approval/decide", "approvalId", "decision")
            assertEquals(id, decision.string("approvalId"))
            assertEquals(choice, decision.string("decision"))
        }
        assertEquals(7, server.requestCount)
    }

    private fun p5Session(status: String = "working") = """
        {"sessionId":"sid","provider":"copilot","title":"Implement UI","cwd":"D:/work","status":"$status",
         "createdAt":"$at","updatedAt":"$at","writable":true,"source":"orca_chat",
         "workspaceId":"wt1","workspaceName":"topic","repoName":"Pane","branch":"main","model":"gpt-6.3-astra",
         "effort":"high","permissionMode":"on-request","lastPreview":"Last reply","resumable":false,
         "canInterrupt":false,"canSendNow":true}
    """.trimIndent().replace("\n", "")

    private fun p5Overview() = """
        {"capabilities":$caps,"remoteDesktop":$remote,"sessions":[${p5Session()},${session(desktop = true)}],
         "pendingApprovals":[],"orcaAvailable":true,
         "workspaces":[
           {"workspaceId":"wt1","name":"topic","repo":"Pane","path":"D:/work","branch":"main","source":"orca","lastActivityAt":"$at"},
           {"workspaceId":"share_projects","name":"Projects","repo":"","path":"D:/Projects","branch":"","source":"share","lastActivityAt":""}],
         "providers":[
           {"id":"codex","name":"Codex","sources":["direct","orca"],"defaultProvider":false,"models":[]},
           {"id":"copilot","name":"GitHub Copilot","sources":["orca"],"defaultProvider":true,
            "models":[{"id":"fast","label":"Fast","isDefault":false,"defaultEffort":"low","efforts":["low"]},
                      {"id":"gpt-6.3-astra","label":"Astra","isDefault":true,"defaultEffort":"high","efforts":["high","xhigh"]}]}]}
    """.trimIndent()

    private fun p5Detail(status: String) = """
        {"session":${p5Session(status)},"messages":[
        {"id":"m1","role":"thinking","text":"Thinking…","createdAt":"$at","kind":"thinking"},
        {"id":"m2","role":"tool","text":"output","createdAt":"$at","kind":"tool","title":"ls","status":"completed"},
        {"id":"m3","role":"tool","text":"Could not move UI.kt to widgets/UI.kt","createdAt":"$at","kind":"diff",
         "title":"UI.kt","status":"failed","diff":"@@ -1 +1 @@\n-old\n+new"}],
        "pendingApprovals":[]}
    """.trimIndent().replace("\n", "")

    @Test fun extendedSchemaAndLaunchFieldsMatchTheSelectedSourceAndWorkspace() {
        server.enqueue(body(p5Overview()))
        server.enqueue(body(p5Detail("working")))
        server.enqueue(body(p5Session()))
        server.enqueue(body(p5Session()))
        server.enqueue(body(session()))
        val overview = api.agentsOverview()
        take("agents/overview", "GET")
        assertTrue(overview.orcaAvailable)
        assertEquals(Instant.parse(at), overview.workspaces.first().lastActivityAt)
        assertNull(overview.workspaces.last().lastActivityAt)
        assertEquals(listOf("high", "xhigh"), overview.providers.last().models.last().efforts)
        val detail = api.agentSession("sid")
        take("agents/session?sessionId=sid", "GET")
        val session = detail.session
        assertEquals(overview.sessions.first(), session)
        assertTrue(session.canSendNow && session.isOrca && session.isActive && !session.canInterrupt)
        assertEquals("Pane / topic", session.workspaceLabel)
        assertEquals("Last reply", session.lastPreview)
        assertEquals("main", session.branch)
        assertEquals("gpt-6.3-astra · high", session.modelLabel)
        assertEquals(listOf("thinking", "tool", "diff"), detail.messages.map { it.kind })
        assertEquals("ls", detail.messages[1].title)
        assertEquals("completed", detail.messages[1].status)
        assertTrue(detail.messages[2].diff.endsWith("+new"))

        api.createAgentSession("copilot", "", "", "start", source = "orca", workspaceId = "wt1",
            model = session.model, effort = "high", permissionMode = "workspace-write")
        val fields = take("agents/session/create")
        fields.exactly("provider", "title", "cwd", "prompt", "source", "workspaceId", "model", "effort", "idempotencyKey")
        assertEquals("wt1", fields.string("workspaceId"))
        assertEquals("", fields.string("cwd"))
        assertEquals("orca", fields.string("source"))
        assertEquals("high", fields.string("effort"))
        api.sendAgentMessage("sid", "urgent", now = true)
        assertTrue(take("agents/session/send").flag("now"))
        api.createAgentSession("codex", "", "", "inspect", "direct", "share_projects", "", " ", "read-only")
        val direct = take("agents/session/create")
        direct.exactly("provider", "title", "cwd", "prompt", "source", "workspaceId", "permissionMode", "idempotencyKey")
        assertEquals("read-only", direct.string("permissionMode"))
    }

    @Test fun optionsRoundTripAndResolveAgainstCurrentCatalogWithoutManualCwd() {
        val overview = json(p5Overview()).overview()
        val choices = AgentChoices(overview, emptyList(), AgentOptions.load(app))
        assertEquals(AgentOptions("orca", "wt1", "copilot", "gpt-6.3-astra", "high"), choices.selected)
        val changed = choices.selected.copy(effort = "xhigh", permissionMode = "read-only")
        changed.save(app)
        val persisted = AgentOptions.load(app)
        assertEquals(changed, persisted)
        assertEquals(persisted, AgentChoices(overview, emptyList(), persisted).selected)
        val next = AgentChoices(overview, emptyList(), persisted.copy(model = "fast"))
        assertEquals("low", next.effort)
        val direct = AgentChoices(overview.copy(orcaAvailable = false), emptyList(), persisted)
        assertEquals(AgentOptions("direct", "share_projects", "codex", "", "", "read-only"), direct.selected)
        val fallback = AgentChoices(overview.copy(workspaces = emptyList()),
            listOf(Share("photos", true, true, true)), direct.selected)
        assertEquals("share_photos", fallback.selected.workspaceId)
        val recent = overview.workspaces.last().copy(workspaceId = "recent_1", source = "recent")
        val directOnly = overview.copy(workspaces = listOf(recent), providers = emptyList())
        val ask = AgentChoices(directOnly, emptyList(), direct.selected.copy(provider = "antigravity"))
        assertEquals("recent_1", ask.selected.workspaceId)
        assertTrue(ask.askOnly)
        assertEquals("on-request", ask.selected.permissionMode)
        val legacy = AgentChoices(json(overview()).overview(), emptyList(), changed)
        assertEquals("direct", legacy.source)
        assertEquals(legacyProviders, legacy.providers.map { it.id })
    }

    @Test fun providerSlugsSourcesAndReadOnlyRulesAreEnforced() {
        for (slug in listOf("", "A", "_codex", "a.b", "a".repeat(33))) {
            assertThrows(IllegalArgumentException::class.java) { json(p5Session().replace("copilot", slug)).agentSession() }
        }
        val terminal = json(p5Session().replace("orca_chat", "orca_terminal")).agentSession()
        assertTrue(terminal.isOrca)
        assertFalse(terminal.writable || terminal.canCompose || terminal.canSendNow)
        val stopped = json(session("stopped")).apply { addProperty("writable", false) }
        assertFalse(stopped.agentSession().canSend)
        stopped.addProperty("resumable", true)
        assertTrue(stopped.agentSession().canSend)
        assertFalse(stopped.agentSession().copy(status = "interrupting").canSendDirect)
        assertTrue(json(session().replace("codex", "a-0_b")).agentSession().canCompose)
        assertThrows(IllegalArgumentException::class.java) { json(session().replace("pane_managed", "unknown")).agentSession() }
        assertThrows(IllegalArgumentException::class.java) { json(p5Detail("idle").replace("completed", "bogus")).detail("sid") }
    }

    private fun frame(status: String) = "event: detail\ndata: ${p5Detail(status)}\n\n"

    @Test fun pinnedSseReadsMultipleDetailFramesIncrementallyAndBindsSessionId() {
        val first = CountDownLatch(1)
        val release = CountDownLatch(1)
        val split = frame("working").replace(",\"messages\"", ",\ndata: \"messages\"")
        server.enqueue(agentStream(": keepalive\n\nevent: other\ndata: ignored\n\n$split",
            ": keepalive\r\n\r\n" + frame("done").replace("\n", "\r\n")) { release.await(6, TimeUnit.SECONDS) })
        val pool = Executors.newSingleThreadExecutor()
        val statuses = CopyOnWriteArrayList<String>()
        try {
            val done = pool.submit {
                api.streamAgentSession("sid", MediaCall()) {
                    statuses.add(it.session.status)
                    first.countDown()
                }
            }
            assertTrue(first.await(4, TimeUnit.SECONDS))
            assertEquals(listOf("working"), statuses)
            val request = server.takeRequest()
            assertEquals("/v1/agents/stream?sessionId=sid", request.target)
            assertEquals("GET", request.method)
            assertEquals("text/event-stream", request.headers["Accept"])
            assertNotNull(request.headers["Pane-Direct-Evidence"])
            release.countDown()
            done.get(4, TimeUnit.SECONDS)
            assertEquals(listOf("working", "done"), statuses)
            server.enqueue(agentStream(frame("done")))
            assertThrows(InvalidResponse::class.java) { api.streamAgentSession("another", MediaCall()) { fail() } }
        } finally {
            release.countDown()
            pool.shutdownNow()
        }
    }

    @Test fun mediaCallAndGuardPauseBothStopABlockedLiveStream() {
        val pool = Executors.newSingleThreadExecutor()
        try {
            for (pause in listOf(false, true)) {
                val received = CountDownLatch(1)
                val release = CountDownLatch(1)
                val call = MediaCall()
                server.enqueue(agentStream(frame("working"), frame("done")) { release.await(6, TimeUnit.SECONDS) })
                try {
                    val done = pool.submit {
                        try {
                            api.streamAgentSession("sid", call) {
                                assertEquals("working", it.session.status)
                                received.countDown()
                            }
                        } catch (_: java.io.IOException) { /* HTTP/2 reset */ }
                    }
                    assertTrue(received.await(4, TimeUnit.SECONDS))
                    if (pause) guard.pause() else call.cancel()
                    done.get(2, TimeUnit.SECONDS)
                } finally { release.countDown() }
            }
        } finally { pool.shutdownNow() }
    }

    private fun alert(seq: Long, key: String, expiry: String? = null): String {
        val category = if (expiry == null) "completed" else "awaiting_approval"
        val extra = if (expiry == null) "" else ""","expiresAt":"$expiry""""
        return """{"kind":"notification","seq":$seq,"dedupeKey":"$key","category":"$category","agent":"codex","sessionId":"sid","title":"Title","summary":"Done","createdAt":"$at","actionable":true$extra}"""
    }

    private fun events(request: RecordedRequest, latest: Long, gap: Boolean = false, payload: String? = null): MockResponse {
        val response = MockResponse.Builder().addHeader("Pane-Latest-Seq", latest.toString())
            .addHeader("Pane-History-Incomplete", gap.toString())
        if (payload == null) return response.code(204).build()
        val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
        envelope.addProperty("messageId", "response")
        envelope.add("payload", json(payload))
        return response.body(envelope.toString()).build()
    }

    private fun since(request: RecordedRequest) =
        Wire.parse(request.body!!.toByteArray()).asJsonObject.getAsJsonObject("payload")["sinceSeq"].asLong

    @Test fun directCatchUpFiltersExpiresDeduplicatesAndPersistsThe204Watermark() {
        repo.save(SyncCursorEntity("pc", 2, 90, false))
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val seq = since(request)
                val payload = when (seq) {
                    2L -> alert(4, "repeat")
                    4L -> alert(5, "repeat")
                    5L -> alert(6, "old", Instant.EPOCH.toString())
                    6L -> alert(7, "approval_required_permit", expires)
                    else -> null
                }
                return events(request, 12, seq == 2L, payload)
            }
        }
        val first = runBlocking { AgentFeed().pull(api, repo, "pc") }
        assertEquals(listOf(7L, 5L), first.recent.map { it.seq })
        assertTrue(first.historyIncomplete)
        assertEquals(2, first.unreadCount(Instant.now()))
        assertEquals(1, first.unreadCount(Instant.parse(expires)))
        assertEquals(2L, repo.cursor("pc")?.lastAckSeq)
        val seen = runBlocking { first.acknowledge(api, repo, "pc") }
        assertEquals(0, seen.unreadCount(Instant.now()))
        assertEquals(SyncCursorEntity("pc", 12, 100, true), repo.cursor("pc"))
        val again = runBlocking { seen.pull(api, repo, "pc") }
        assertEquals(first.recent, again.recent)
        assertEquals(listOf(5L), again.reconcile(emptyList()).recent.map { it.seq })
        assertTrue(first.recent.first().expired(Instant.parse(expires)))
        for (cursor in listOf(2L, 4L, 5L, 6L, 7L, 12L)) {
            val envelope = take("events/catch-up")
            assertEquals("control", envelope.string("lane"))
            assertEquals(json("""{"kind":"catch_up","sinceSeq":$cursor}"""), envelope["payload"])
        }
        repo.revoke("pc")
        assertNull(repo.cursor("pc"))
    }

    @Test fun fullBacklogDrainsTo204InOnePullAndOnlyFiftyRecentAlertsRemain() {
        repo.save(SyncCursorEntity("pc", 3, 90, false))
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val seq = since(request)
                if (seq == 104L) return events(request, 107)
                val key = if (seq == 90L || seq == 100L) "repeated" else "key_$seq"
                return events(request, 107, payload = alert(seq + 1, key))
            }
        }
        val feed = runBlocking { AgentFeed().pull(api, repo, "pc") }
        assertEquals(102, server.requestCount)
        assertEquals((104L downTo 54L).filterNot { it == 91L }, feed.recent.map { it.seq })
        assertEquals(3L, repo.cursor("pc")?.lastAckSeq)
        runBlocking { feed.acknowledge(api, repo, "pc") }
        assertEquals(SyncCursorEntity("pc", 107, 100, false), repo.cursor("pc"))
    }

    @Test fun malformedCatchUpCannotAdvanceOrRewindTheCursor() {
        val previous = SyncCursorEntity("pc", 8, 90, true)
        repo.save(previous)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest) = when (server.requestCount) {
                1 -> events(request, 5, gap = false)
                2 -> events(request, 5, gap = true, payload = alert(4, "invalid"))
                3 -> events(request, 10, payload = alert(9, "valid"))
                else -> events(request, 10, payload = alert(9, "repeated_seq"))
            }
        }
        repeat(3) {
            assertThrows(InvalidResponse::class.java) { runBlocking { AgentFeed().pull(api, repo, "pc") } }
            assertEquals(previous, repo.cursor("pc"))
        }
        assertThrows(IllegalArgumentException::class.java) { repo.save(previous.copy(lastAckSeq = 5)) }
        assertThrows(IllegalArgumentException::class.java) { repo.resetEventCursor(previous, EventPage(null, 5, false)) }
        repo.save(previous.copy(lastAckSeq = 9))
        assertThrows(IllegalStateException::class.java) { repo.resetEventCursor(previous, EventPage(null, 5, true)) }
        assertEquals(9L, repo.cursor("pc")?.lastAckSeq)
    }

    @Test fun daemonLedgerEventsPreserveDirectOnlyAndOnlyLinkKnownSessions() {
        val ref = """{"agentInstance":"instance","sessionId":"sid","turnId":"turn","approvalId":"permit","version":1,"expiresAt":"$expires"}"""
        val ledger = """{"kind":"notification","seq":1,"eventId":"e","agent":"antigravity","occurredAt":"$at","dedupeKey":"turn_failed_1","eventType":"awaiting_reply","delivery":"direct_only","thirdPartyPush":false,"signalingRelay":false}"""
        val event = json(ledger)
        assertNull(event.notification().sessionId)
        event.addProperty("eventType", "awaiting_approval")
        event.add("approvalRef", json(ref))
        val approvalEvent = event.notification()
        assertEquals("sid", approvalEvent.sessionId)
        assertEquals("permit", approvalEvent.approvalId)
        assertEquals(Instant.parse(expires), approvalEvent.expiresAt)
        event.addProperty("thirdPartyPush", true)
        assertThrows(IllegalArgumentException::class.java) { event.notification() }
    }

    @Test fun approvalsRequireMatchingWritableSessionAndUseLiveExpiryWhenAbsentFromAlert() {
        val mixed = detail("waiting_approval", approval.replace("sid", "another"))
        assertThrows(IllegalArgumentException::class.java) { json(mixed).detail("sid") }
        val readOnly = overview(approval.replace("sid", "desktop"))
        assertThrows(IllegalArgumentException::class.java) { json(readOnly).overview() }
        val alert = json(alert(1, "approval_required_permit").replace("completed", "awaiting_approval")).notification()
        val live = json(overview(approval)).overview().pendingApprovals
        val feed = AgentFeed(listOf(alert)).reconcile(live)
        assertEquals(Instant.parse(expires), feed.recent.single().expiresAt)
        assertTrue(feed.reconcile(listOf(live.single().copy(expiresAt = Instant.EPOCH))).recent.isEmpty())
    }

    private fun await(condition: () -> Boolean) {
        repeat(1000) {
            main.idle()
            if (condition()) return
            Thread.sleep(10)
        }
        fail("Timed out waiting for an agent response")
    }

    private fun ready() {
        await { !vm.state.busy }
        assertTrue(vm.state.available)
    }

    @Volatile private var status = "idle"
    @Volatile private var pending = ""
    @Volatile private var conflict = false
    @Volatile private var connected = false
    @Volatile private var detailReads = 0
    @Volatile private var decisions = 0

    private fun launchHost(catchUp: (RecordedRequest) -> MockResponse = { request ->
        if (since(request) == 0L) events(request, 3, true, alert(2, "completed")) else events(request, 3)
    }) {
        server.serveMovie()
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.target) {
                "/v1/events/catch-up" -> catchUp(request)
                "/v1/agents/overview" -> body(overview(pending))
                "/v1/agents/session?sessionId=desktop" -> body(detail("idle", desktop = true))
                "/v1/agents/session?sessionId=sid" -> {
                    detailReads++
                    body(detail(status, pending))
                }
                "/v1/agents/session/create", "/v1/agents/session/send" -> {
                    status = "running"
                    body(session(status))
                }
                "/v1/agents/session/interrupt" -> {
                    pending = ""
                    status = "interrupted"
                    body(session(status))
                }
                "/v1/agents/approval/decide" -> {
                    decisions++
                    pending = ""
                    status = "running"
                    val approve = Wire.parse(request.body!!.toByteArray()).asJsonObject.string("decision") == "approve"
                    val result = if (approve) "approved" else "rejected"
                    if (conflict) MockResponse.Builder().code(409).build()
                    else body("""{"approvalId":"permit","status":"$result"}""")
                }
                else -> normal.dispatch(request)
            }
        }
        val factory = viewModelFactory {
            initializer {
                LanViewModel(app, openRepository = { repo }) { _, _ ->
                    connected = true
                    object : MonitoredPath {
                        override val guard = loopbackGuard(server.port)
                        override fun close() = guard.close()
                    }
                }
            }
        }
        vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
        connectShares()
    }

    private fun connectShares() {
        connected = false
        vm.connect(Computer("pc", "PC", false), "")
        await { connected }
        main.idleFor(Duration.ofMillis(400))
        ready()
        assertEquals(HostTab.SHARES, vm.state.tab)
    }

    private fun connect() {
        launchHost()
        assertNull(repo.cursor("pc"))
        assertEquals("sid", vm.state.alerts.recent.single().sessionId)
        vm.selectTab(HostTab.AGENTS)
        ready()
        assertEquals(3L, repo.cursor("pc")?.lastAckSeq)
        assertTrue(vm.state.agentsVisible)
        assertTrue(vm.state.alerts.historyIncomplete)
        assertEquals(2, vm.state.agents!!.sessions.size)
    }

    private val posted = CopyOnWriteArrayList<JsonObject>()
    @Volatile private var streams = 0

    private fun connectOrca(stream: () -> MockResponse) {
        launchHost()
        status = "working"
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.target) {
                "/v1/agents/overview" -> body(p5Overview())
                "/v1/agents/session?sessionId=sid" -> {
                    detailReads++
                    body(p5Detail(status))
                }
                "/v1/agents/stream?sessionId=sid" -> {
                    streams++
                    stream()
                }
                "/v1/agents/session/send" -> {
                    posted.add(Wire.parse(request.body!!.toByteArray()).asJsonObject)
                    status = "working"
                    body(p5Session(status))
                }
                else -> normal.dispatch(request)
            }
        }
        vm.selectTab(HostTab.AGENTS)
        ready()
        vm.openAgentSession("sid")
        ready()
        await { streams > 0 }
    }

    @Test fun unsupportedThenNonSseThenEofAllFallBackToPollingWhileOpen() {
        connectOrca {
            when (streams) {
                1 -> MockResponse.Builder().code(404).build()
                2 -> body("{}")
                else -> agentStream(frame("working"))
            }
        }
        for (attempt in 1..3) {
            if (attempt > 1) {
                status = "working"
                vm.refreshVisible()
                ready()
                await { streams == attempt }
            }
            status = "done"
            await {
                main.idleFor(Duration.ofMillis(2500))
                vm.state.agentDetail?.session?.status == "done"
            }
            assertFalse(vm.state.agentLive)
            assertTrue(vm.state.available)
        }
        vm.back()
        ready()
        val before = detailReads
        main.idleFor(Duration.ofSeconds(30))
        assertEquals(before, detailReads)
    }

    @Test fun liveTurnCompletionDrainsOnlyTheHeadAndOrcaSendNowBypassesQueue() {
        val release = CountDownLatch(1)
        try {
            connectOrca {
                if (streams == 1) agentStream(frame("working"), frame("completed")) { release.await(8, TimeUnit.SECONDS) }
                else MockResponse.Builder().code(404).build()
            }
            await { vm.state.agentLive }
            vm.sendAgentMessage("one")
            vm.sendAgentMessage("remove")
            vm.sendAgentMessage("two")
            val key = vm.state.queuedPrompts.first().key
            vm.cancelQueued(vm.state.queuedPrompts[1].key)
            assertEquals(listOf("one", "two"), vm.state.queuedPrompts.map { it.text })
            assertTrue(posted.isEmpty())
            release.countDown()
            await { posted.isNotEmpty() && !vm.state.busy }
            assertEquals("one", posted.single().string("message"))
            assertEquals(key, posted.single().string("idempotencyKey"))
            assertFalse(posted.single().has("now"))
            assertEquals("two", vm.state.queuedPrompts.single().text)
            vm.sendAgentMessage("urgent", now = true)
            ready()
            assertTrue(posted.last().flag("now"))
            assertEquals("urgent", posted.last().string("message"))
            assertEquals("two", vm.state.queuedPrompts.single().text)
            vm.back()
            ready()
            assertTrue(vm.state.queuedPrompts.isEmpty())
            vm.openAgentSession("sid")
            ready()
            assertEquals("two", vm.state.queuedPrompts.single().text)
            vm.retire("pc")
            await { !vm.state.busy }
            assertTrue(vm.state.agentQueues.isEmpty())
        } finally { release.countDown() }
    }

    @OptIn(androidx.compose.ui.ExperimentalComposeUiApi::class)
    @Config(instrumentedPackages = ["dev.pane.app.ui"])
    @Test fun failedDiffShowsFailureAndCountsThenExpandsToBothOutputAndPatch() {
        connectOrca { MockResponse.Builder().code(404).build() }
        Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            lateinit var root: RootForTest
            activity.setContent {
                root = LocalView.current as RootForTest
                MaterialTheme { AgentSessionScreen(vm, gate) }
            }
            main.idleFor(Duration.ofMillis(200))
            fun nodes(merge: Boolean) = root.semanticsOwner.getAllSemanticsNodes(mergingEnabled = merge).map { it.config }
            val header = nodes(merge = true).single { node ->
                node.getOrNull(SemanticsProperties.Text)?.any { it.text == "UI.kt" } == true
            }
            assertTrue(header[SemanticsProperties.ContentDescription].contains(activity.getString(R.string.agent_failed)))
            assertTrue(header[SemanticsProperties.Text].map { it.text }.containsAll(listOf("+1", "-1")))
            assertTrue(header[SemanticsActions.OnClick].action!!.invoke())
            Snapshot.sendApplyNotifications()
            main.idleFor(Duration.ofMillis(200))
            // The horizontally scrollable patch composes its lines during measurement.
            root.measureAndLayoutForTest()
            val visible = nodes(merge = false).flatMap { it.getOrNull(SemanticsProperties.Text).orEmpty() }.map { it.text }
            val expected = listOf("Could not move UI.kt to widgets/UI.kt", "@@ -1 +1 @@", "-old", "+new")
            assertTrue("Expanded timeline text $visible", visible.containsAll(expected))
        }
    }

    // Keep the manually driven Compose frame clock in its own Robolectric sandbox.
    @Config(instrumentedPackages = ["dev.pane.app.ui"])
    @Test fun workbenchAndMarkdownLayOutAtPhoneWidthAndCopyEntireCodeBlock() {
        connect()
        // Step the frame clock explicitly. The sheet and activity indicator
        // schedule subsequent animation frames even while the UI is idle.
        ShadowChoreographer.setPaused(true)
        try {
            renderWorkbench()
            main.idleFor(Duration.ofMillis(100))
        } finally {
            ShadowChoreographer.setPaused(false)
        }
    }

    private fun renderWorkbench() {
        val sheet = mutableStateOf(false)
        val code = "val greeting = \"Hello\"".repeat(16)
        val markdown = "# Heading\n> **quote**\n- item\n```kotlin\n$code\n```"
        val preview = mutableStateOf(true)
        Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            var bounds = Rect.Zero
            activity.setContent {
                MaterialTheme {
                    if (preview.value) {
                        Box(Modifier.onGloballyPositioned { bounds = it.boundsInWindow() }) {
                            AgentMarkdown(markdown)
                        }
                    } else if (vm.state.agentsVisible) {
                        AgentCenter(vm, gate)
                        if (sheet.value) NewSessionSheet(vm, json(p5Overview()).overview()) { sheet.value = false }
                    } else {
                        Column {
                            AgentSessionHeader(vm)
                            AgentSessionScreen(vm, gate)
                        }
                    }
                }
            }
            main.idleFor(Duration.ofMillis(200))
            assertTrue(bounds.width > 0f && bounds.height > 0f)
            val clipboard = activity.getSystemService(android.content.ClipboardManager::class.java)
            assertTrue(copyText(activity, "kotlin", code))
            assertEquals(code, clipboard!!.primaryClip!!.getItemAt(0).text.toString())
            preview.value = false
            main.idleFor(Duration.ofMillis(200))
            sheet.value = true
            main.idleFor(Duration.ofMillis(400))
            sheet.value = false
            status = "running"
            vm.openAgentSession("sid")
            ready()
            vm.sendAgentMessage("Next task")
            main.idleFor(Duration.ofMillis(200))
            assertEquals("Next task", vm.state.queuedPrompts.single().text)
            // Dispose the repeating animations and drain pending frame callbacks
            // before Robolectric resets the main looper for the next activity.
            activity.setContentView(android.view.View(activity))
            main.idleFor(Duration.ofMillis(100))
        }
    }

    @Test fun staleIdleReadsCannotDrainTwoPromptsAndRetryKeepsTheSameKey() {
        connect()
        status = "running"
        vm.openAgentSession("sid")
        ready()
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.target != "/v1/agents/session/send") return normal.dispatch(request)
                posted.add(Wire.parse(request.body!!.toByteArray()).asJsonObject)
                return if (posted.size == 1) MockResponse.Builder().code(409).build() else body(session("running"))
            }
        }
        vm.sendAgentMessage("first")
        vm.sendAgentMessage("second")
        status = "completed"
        vm.refreshVisible()
        await { posted.size == 1 && !vm.state.busy }
        assertTrue(vm.state.queuedPrompts.first().attempted)
        assertTrue(vm.dispatchQueued(retry = true))
        ready()
        assertEquals(posted.first(), posted.last())
        assertEquals("second", vm.state.queuedPrompts.single().text)
        vm.refreshVisible()
        ready()
        assertEquals(2, posted.size)
        status = "running"
        vm.refreshVisible()
        ready()
        status = "done"
        vm.refreshVisible()
        await { vm.state.queuedPrompts.isEmpty() && !vm.state.busy }
        assertEquals(listOf("first", "first", "second"), posted.map { it.string("message") })
    }

    @Test fun pollingDrainsRunningQueueButNeverInBackgroundOrDuringApproval() {
        connect()
        status = "running"
        vm.openAgentSession("sid")
        ready()
        vm.sendAgentMessage("later")
        vm.sendAgentMessage("discard")
        vm.cancelQueued(vm.state.queuedPrompts.last().key)
        assertEquals("later", vm.state.queuedPrompts.single().text)
        status = "waiting_approval"
        main.idleFor(Duration.ofMillis(2500))
        await { vm.state.agentDetail?.session?.needsAttention == true }
        vm.background()
        status = "idle"
        main.idleFor(Duration.ofSeconds(10))
        assertEquals("later", vm.state.queuedPrompts.single().text)
        vm.foreground()
        await { vm.state.queuedPrompts.isEmpty() && !vm.state.busy }
        assertEquals("running", vm.state.agentDetail!!.session.status)
    }

    @Test fun leavingOrLockingAnOrcaScreenStopsDeliveryAndRestartsOnReturn() {
        val release = CountDownLatch(1)
        try {
            connectOrca { agentStream(frame("working"), frame("done")) { release.await(8, TimeUnit.SECONDS) } }
            await { vm.state.agentLive }
            vm.background()
            assertFalse(vm.state.agentLive)
            vm.foreground()
            ready()
            await { streams == 2 && vm.state.agentLive }
            vm.back()
            ready()
            release.countDown()
            vm.refreshVisible()
            ready()
            assertNull(vm.state.agentDetail)
            assertFalse(vm.state.agentLive)
            assertTrue(vm.state.agentsVisible)
        } finally { release.countDown() }
    }

    @Test fun unseenBadgeSurvivesReconnectUntilAgentsIsOpened() {
        launchHost()
        assertEquals(1, vm.state.alerts.unreadCount(Instant.now()))
        assertNull(repo.cursor("pc"))
        vm.back()
        assertEquals(Screen.COMPUTERS, vm.state.screen)
        connectShares()
        assertEquals("completed", vm.state.alerts.recent.single().dedupeKey)
        assertEquals(1, vm.state.alerts.unreadCount(Instant.now()))
        assertNull(repo.cursor("pc"))
        vm.refreshVisible()
        ready()
        assertNull(repo.cursor("pc"))
        vm.selectTab(HostTab.AGENTS)
        ready()
        assertEquals(1, vm.state.alerts.recent.size)
        assertEquals(0, vm.state.alerts.unreadCount(Instant.now()))
        assertEquals(SyncCursorEntity("pc", 3, 100, true), repo.cursor("pc"))
        vm.back()
        connectShares()
        assertTrue(vm.state.alerts.recent.isEmpty())
    }

    @Test fun confirmedLedgerRollbackResetsCursorRefreshesOverviewAndAcceptsLowSequences() {
        repo.save(SyncCursorEntity("pc", 5, 90, false))
        launchHost { request ->
            when (since(request)) {
                5L -> events(request, 2, gap = true)
                2L -> events(request, 3, payload = alert(3, "after_reset"))
                else -> events(request, 3)
            }
        }
        assertEquals(SyncCursorEntity("pc", 2, 100, true), repo.cursor("pc"))
        assertNotNull(vm.state.agents)
        assertTrue(vm.state.alerts.historyIncomplete)
        assertFalse(vm.state.alerts.unavailable)
        vm.selectTab(HostTab.AGENTS)
        ready()
        assertEquals("after_reset", vm.state.alerts.recent.single().dedupeKey)
        assertEquals(SyncCursorEntity("pc", 3, 100, true), repo.cursor("pc"))
    }

    @Test fun interruptCancelsTurnsWaitingForApprovalWithoutSubmittingAnyDecision() {
        connect()
        for (waiting in listOf("waiting_approval", "awaiting_approval")) {
            status = waiting
            pending = approval
            vm.openAgentSession("sid")
            ready()
            val session = vm.state.agentDetail!!.session
            assertTrue(session.canInterrupt)
            assertFalse(session.copy(writable = false).canInterrupt)
            assertFalse(session.copy(status = "interrupting").canInterrupt)
            assertEquals(1, vm.state.approvals.size)
            vm.interruptAgentSession()
            ready()
            assertEquals("interrupted", vm.state.agentDetail!!.session.status)
            assertTrue(vm.state.approvals.isEmpty())
            assertEquals(0, decisions)
            vm.back()
            ready()
        }
    }

    @Test fun discoveredSessionsAreReadOnlyAndManagedSessionsCreateInterruptAndSend() {
        connect()
        vm.openAgentSession("desktop")
        ready()
        assertEquals(Screen.AGENT_SESSION, vm.state.screen)
        assertFalse(vm.state.agentDetail!!.session.canSend)
        val count = server.requestCount
        vm.sendAgentMessage("blocked")
        vm.interruptAgentSession()
        ready()
        assertEquals(count, server.requestCount)
        vm.back()
        ready()
        assertTrue(vm.state.agentsVisible)
        vm.createAgentSession("codex", "", "", "start")
        ready()
        assertEquals("running", vm.state.agentDetail!!.session.status)
        vm.interruptAgentSession()
        ready()
        assertEquals("interrupted", vm.state.agentDetail!!.session.status)
        var sent = false
        vm.sendAgentMessage("go") { sent = true }
        ready()
        assertTrue(sent)
        assertEquals("running", vm.state.agentDetail!!.session.status)
        val before = server.requestCount
        vm.sendAgentMessage("duplicate")
        assertEquals(before, server.requestCount)
    }

    @Test fun approvalDenialSendsNothingAndSettledApprovalRefreshesWithoutDisconnect() {
        pending = approval
        status = "awaiting_approval"
        connect()
        val item = vm.state.approvals.single()
        accept = false
        vm.decideAgentApproval(item, true, gate)
        ready()
        assertEquals(0, decisions)
        assertEquals(UiMessage(R.string.verification_stopped), vm.state.message)
        assertEquals(api.approvalTarget("permit") to Policy.STRONG, prompts.single())
        vm.decideAgentApproval(item, false, gate)
        ready()
        assertEquals(0, decisions)
        assertEquals(api.approvalTarget("permit", "reject") to Policy.STRONG, prompts.last())
        accept = true
        vm.decideAgentApproval(item, false, gate)
        ready()
        assertTrue(vm.state.approvals.isEmpty())
        assertEquals(1, decisions)
        assertEquals(3, prompts.size)

        pending = approval
        conflict = true
        status = "waiting_approval"
        vm.openAgentSession(vm.state.alerts.recent.single().sessionId!!)
        ready()
        assertEquals("waiting_approval", vm.state.agentDetail!!.session.status)
        vm.decideAgentApproval(vm.state.approvals.single(), true, gate)
        ready()
        assertEquals(2, decisions)
        assertEquals(4, prompts.size)
        assertTrue(vm.state.approvals.isEmpty())
        assertEquals(UiMessage(R.string.agent_approval_closed), vm.state.message)
        assertEquals("running", vm.state.agentDetail!!.session.status)
        assertEquals(2, detailReads)
    }

    @Test fun sessionPollingFollowsRunningAndApprovalStatesAndStopsOnBackLockAndRevoke() {
        connect()
        status = "running"
        vm.openAgentSession("sid")
        ready()
        status = "awaiting_approval"
        pending = approval
        main.idleFor(Duration.ofMillis(2499))
        assertEquals(1, detailReads)
        main.idleFor(Duration.ofMillis(1))
        await { vm.state.approvals.isNotEmpty() }
        assertEquals(2, detailReads)
        vm.background()
        main.idleFor(Duration.ofSeconds(6))
        assertEquals(2, detailReads)
        vm.foreground()
        ready()
        assertEquals(3, detailReads)
        status = "completed"
        pending = ""
        main.idleFor(Duration.ofMillis(2500))
        await { vm.state.agentDetail?.session?.status == "completed" }
        main.idleFor(Duration.ofSeconds(6))
        assertEquals(4, detailReads)
        status = "running"
        vm.refreshVisible()
        ready()
        vm.back()
        ready()
        main.idleFor(Duration.ofSeconds(6))
        assertEquals(5, detailReads)
        vm.openAgentSession("sid")
        ready()
        vm.retire("pc")
        await { !vm.state.busy }
        main.idleFor(Duration.ofSeconds(6))
        assertEquals(6, detailReads)
        assertFalse(vm.state.available)
        assertNull(vm.state.agents)
        assertNull(vm.state.agentDetail)
        assertTrue(vm.state.alerts.recent.isEmpty())
        assertNull(repo.cursor("pc"))
    }

    @Test fun backgroundDuringConfirmationDiscardsLateBiometricSuccess() {
        pending = approval
        status = "awaiting_approval"
        connect()
        vm.openAgentSession("sid")
        ready()
        lateinit var confirm: (Boolean) -> Unit
        val delayed = AuthGate(Prompt { target, _, done ->
            if (target == null) done(true) else confirm = done
        }, { 0L })
        delayed.unlock { assertTrue(it) }
        vm.decideAgentApproval(vm.state.approvals.single(), true, delayed)
        assertTrue(vm.state.busy)
        vm.background()
        confirm(true)
        ready()
        vm.foreground()
        ready()
        assertEquals(0, decisions)
        assertEquals("permit", vm.state.approvals.single().approvalId)
    }

    @Test fun backCancelsAnInFlightPollAndPreventsLateNavigation() {
        connect()
        status = "running"
        vm.openAgentSession("sid")
        ready()
        val normal = server.dispatcher
        val reply = CountDownLatch(1)
        val started = CountDownLatch(1)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (!request.target.startsWith("/v1/agents/session?")) return normal.dispatch(request)
                started.countDown()
                reply.await(5, TimeUnit.SECONDS)
                return body(detail("awaiting_approval", approval))
            }
        }
        try {
            main.idleFor(Duration.ofMillis(2500))
            assertTrue(started.await(5, TimeUnit.SECONDS))
            vm.back()
            ready()
            assertTrue(vm.state.agentsVisible)
        } finally {
            reply.countDown()
        }
        vm.refreshVisible()
        ready()
        main.idleFor(Duration.ofSeconds(6))
        assertNull(vm.state.agentDetail)
        assertTrue(vm.state.agentsVisible)
        assertTrue(vm.state.approvals.isEmpty())
    }

    private fun addLauncher(packageName: String) {
        val manager = shadowOf(app.packageManager)
        val component = ComponentName(packageName, "$packageName.Launcher")
        manager.addActivityIfNotPresent(component)
        manager.addIntentFilterForActivity(component, IntentFilter(Intent.ACTION_MAIN).apply {
            addCategory(Intent.CATEGORY_LAUNCHER)
        })
    }

    @Test fun moonlightPrefersOfficialLauncherThenForkAndNeverPassesTheHostUri() {
        val launched = mutableListOf<Intent>()
        val context = object : ContextWrapper(app) {
            override fun startActivity(value: Intent) { launched.add(value) }
        }
        openMoonlight(context)
        assertTrue(launched.isEmpty())
        assertEquals(app.getString(R.string.remote_unavailable), ShadowToast.getTextOfLatestToast())
        addLauncher("com.limelight.noir")
        openMoonlight(context)
        addLauncher("com.limelight")
        openMoonlight(context)
        assertEquals(listOf("com.limelight.noir", "com.limelight"), launched.map { it.component?.packageName })
        for (intent in launched) {
            assertEquals(Intent.ACTION_MAIN, intent.action)
            assertNull(intent.data)
            assertNull(intent.extras)
        }
    }

    @Test fun pendingRemoteConfirmationChecksDesktopAndSessionButIgnoresUnrelatedMessages() {
        connect()
        var answer: ((Boolean) -> Unit)? = null
        val delayed = AuthGate(Prompt { target, _, done ->
            if (target == null) done(true) else answer = done
        }, { 0L })
        delayed.unlock { assertTrue(it) }
        var launches = 0
        vm.openRemote(delayed) { launches++ }
        vm.note(UiMessage(R.string.downloaded))
        checkNotNull(answer)(true)
        assertEquals(1, launches)

        vm.openRemote(delayed) { launches++ }
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest) = if (request.target == "/v1/agents/overview")
                body(overview().replace("192.168.8.106", "192.168.8.107")) else normal.dispatch(request)
        }
        vm.selectTab(HostTab.AGENTS)
        ready()
        assertEquals("192.168.8.107", vm.state.agents?.remoteDesktop?.hostAddress)
        checkNotNull(answer)(true)
        assertEquals(1, launches)

        vm.openRemote(delayed) { launches++ }
        vm.pairingScreen()
        checkNotNull(answer)(true)
        assertEquals(1, launches)
    }

    @Test fun sunshineStatusAndAuthorizedMoonlightLaunchHandleRemovedActivity() {
        connect()
        val desktop = vm.state.agents!!.remoteDesktop
        assertEquals(R.string.remote_sunshine_stopped, desktop.statusLabel)
        assertEquals(R.string.remote_sunshine_missing, desktop.copy(sunshineInstalled = false).statusLabel)
        assertEquals(R.string.remote_sunshine_running, desktop.copy(sunshineRunning = true).statusLabel)
        assertTrue(desktop.copy(moonlightUri = "").canLaunch)
        assertFalse(desktop.copy(hostAddress = "example.com", moonlightUri = "moonlight://example.com").canLaunch)
        assertTrue(desktop.copy(hostAddress = "fd00::2", moonlightUri = "moonlight://[fd00::2]").canLaunch)

        addLauncher("com.limelight")
        var intent: Intent? = null
        val missing = object : ContextWrapper(app) {
            override fun startActivity(value: Intent) {
                intent = value
                throw ActivityNotFoundException()
            }
        }
        accept = false
        vm.openRemote(gate) { openMoonlight(missing) }
        assertNull(intent)
        accept = true
        vm.openRemote(gate) { openMoonlight(missing) }
        assertEquals(OperationType.REMOTE_CONTROL, prompts.last().first.operationType)
        assertEquals(Policy.STRONG, prompts.last().second)
        assertEquals("com.limelight", intent!!.component?.packageName)
        assertNull(intent!!.data)
        assertEquals(app.getString(R.string.remote_unavailable), ShadowToast.getTextOfLatestToast())
        assertTrue(vm.state.available)
    }
}
