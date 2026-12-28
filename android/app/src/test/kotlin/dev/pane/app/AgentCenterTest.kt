package dev.pane.app

import android.content.ActivityNotFoundException
import android.content.ComponentName
import android.content.ContextWrapper
import android.content.Intent
import android.content.IntentFilter
import android.os.Looper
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
import dev.pane.app.ui.*
import kotlinx.coroutines.runBlocking
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.junit.*
import org.junit.Assert.*
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.shadows.ShadowToast
import java.net.InetAddress
import java.time.Duration
import java.time.Instant
import java.util.UUID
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
        assertEquals(47984, summary.remoteDesktop.sunshinePort)
        take("agents/overview", "GET")
        val result = api.agentSession("sid")
        assertEquals(summary.pendingApprovals, result.pendingApprovals)
        assertEquals(listOf("user", "assistant", "system", "tool"), result.messages.map { it.role })
        assertTrue(result.session.active)
        take("agents/session?sessionId=sid", "GET")

        val ids = mutableSetOf<UUID>()
        fun keyed(route: String, vararg args: String): JsonObject {
            val fields = take(route)
            fields.exactly("idempotencyKey", *args)
            assertTrue(ids.add(UUID.fromString(fields.string("idempotencyKey"))))
            return fields
        }
        assertTrue(api.createAgentSession("codex", "Title", "D:/work", "开始").active)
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

        fun token(id: String): OperationAuthToken {
            var issued: OperationAuthToken? = null
            gate.authorize(api.approvalTarget(id)) { issued = it }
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
        assertEquals("rejected", api.decideAgentApproval("other", "reject").status)
        for ((id, choice) in listOf("permit" to "approve", "other" to "reject")) {
            val decision = keyed("agents/approval/decide", "approvalId", "decision")
            assertEquals(id, decision.string("approvalId"))
            assertEquals(choice, decision.string("decision"))
        }
        assertEquals(7, server.requestCount)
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
        assertTrue(vm.state.approvals.isEmpty())
        assertEquals(1, decisions)
        assertEquals(1, prompts.size)

        accept = true
        pending = approval
        conflict = true
        status = "waiting_approval"
        vm.openAgentSession(vm.state.alerts.recent.single().sessionId!!)
        ready()
        assertEquals("waiting_approval", vm.state.agentDetail!!.session.status)
        vm.decideAgentApproval(vm.state.approvals.single(), true, gate)
        ready()
        assertEquals(2, decisions)
        assertEquals(2, prompts.size)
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
        val reply = java.util.concurrent.CountDownLatch(1)
        val started = java.util.concurrent.CountDownLatch(1)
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
