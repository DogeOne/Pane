package dev.pane.app

import dev.pane.app.api.*
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.netguard.Evidence
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.*
import dev.pane.app.ui.request
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.Dispatcher
import mockwebserver3.RecordedRequest
import okhttp3.Protocol
import okhttp3.TlsVersion
import org.junit.*
import org.junit.Assert.*
import java.io.IOException
import java.net.InetAddress
import java.util.concurrent.*
import javax.net.ssl.*

class TransportTest {
    private val host = DeviceIdentity.generate()
    private val phone = DeviceIdentity.generate()
    private val loop = InetAddress.getByName("127.0.0.1")
    private val server = MockWebServer()
    private lateinit var guard: DirectPathGuard
    private val epochs = mutableListOf<Long>()

    private fun start(h2: Boolean = true) {
        server.useHttps(serverTls(host, phone))
        server.requireClientAuth()
        if (!h2) server.protocols = listOf(Protocol.HTTP_1_1)
        server.start(loop, 0)
        guard = loopbackGuard(server.port)
    }

    private fun client(pin: String = host.pin) = DirectClient(guard, phone, pin) { epochs.add(it) }
    private fun api() = PaneLanApi(BusinessClient("pc", client()) {})

    @Test fun browseStatAndProbeUseCorrectPlainAndEnvelopedContracts() {
        start()
        val version = fileVersion()
        server.serveMovie(version)
        api().use { lan ->
            assertEquals(Share("videos", true, true, true), lan.shares().single())
            val page = lan.browse("videos", "")
            assertEquals("256", page.nextCursor)
            assertTrue(lan.browse("videos", "", page.nextCursor).entries.isEmpty())
            assertEquals(page.entries.single(), lan.stat("videos", "film.mp4"))
            val blocked = assertThrows(LanFailure::class.java) { lan.browse("blocked", "") }
            assertTrue(blocked.denied)
            assertEquals("access_denied", blocked.code)
            assertEquals(1234, lan.probeMedia("grant", version).durationMs)
            server.takeRequest()
            val browse = Wire.parse(server.takeRequest().body!!.toByteArray()).asJsonObject
            assertEquals("control", browse.string("lane"))
            assertEquals("", browse.getAsJsonObject("payload").getAsJsonObject("target").string("relativePath"))
            repeat(3) { server.takeRequest() }
            val probe = Wire.parse(server.takeRequest().body!!.toByteArray()).asJsonObject
            probe.exactly("fileId", "fileVersion")
        }
    }

    @Test fun browseUsesDefaultTargetAndKeepsSortingOutsideTheEnvelopeAcrossPages() {
        start()
        server.serveMovie()
        api().use { lan ->
            lan.browse("videos", "")
            assertEquals("/v1/files/browse", server.takeRequest().target)
            for (by in SortBy.entries) {
                val path = "/v1/files/browse?sortBy=${by.name.lowercase()}&sortOrder=desc"
                val first = lan.browse("videos", "第2集 +%", sortBy = by, sortOrder = SortOrder.DESC)
                lan.browse("videos", "第2集 +%", first.nextCursor, by, SortOrder.DESC)
                repeat(2) { page ->
                    val request = server.takeRequest()
                    assertEquals(path, request.target)
                    val body = Wire.parse(request.body!!.toByteArray()).asJsonObject.getAsJsonObject("payload")
                    assertEquals("第2集 +%", body.getAsJsonObject("target").string("relativePath"))
                    assertFalse(body.has("sortBy") || body.has("sortOrder"))
                    assertEquals(page == 1, body.has("cursor"))
                }
            }
            lan.browse("videos", "", sortBy = SortBy.SIZE)
            assertEquals("/v1/files/browse?sortBy=size&sortOrder=asc", server.takeRequest().target)
        }
    }

    @Test fun previewRoutesArePlainVersionBoundAndStrictlyBase64UrlEncoded() {
        start()
        val version = fileVersion()
        val data = byteArrayOf(-1, -40, -5, -1, -39)
        val common = """"fileId":"grant","fileVersion":${version.canonical},"contentType":"image/jpeg","dataBase64Url":"${data.base64Url()}""""
        val dimensions = """"width":320,"height":180"""
        val still = """{$common,$dimensions}"""
        val video = """{$common,$dimensions,"durationMs":5412000}"""
        val sheet = """{$common,"durationMs":5412000,"frameWidth":160,"frameHeight":90,"cols":6,"rows":4,"timestampsMs":[0,500,9000,45000]}"""
        for (body in listOf(still, video, sheet, still.replace("grant", "other"),
            sheet.replace(version.canonical, fileVersion(22).canonical),
            still.replace(data.base64Url(), data.base64Url() + "="),
            sheet.replace("[0,500,9000,45000]", "[0,25,1]"),
            sheet.replace("\"cols\":6", "\"cols\":0"), video.replace("image/jpeg", "image/png"))) enqueue("1", body)
        server.enqueue(MockResponse.Builder().code(403).build())
        server.enqueue(MockResponse.Builder().code(409).body("""{"code":"version_mismatch"}""").build())
        api().use { lan ->
            val image = lan.thumbnail("grant", version)
            assertNull(image.durationMs)
            assertArrayEquals(data, image.bytes)
            assertEquals(5412000L, lan.thumbnail("grant", version).durationMs)
            val strip = lan.filmstrip("grant", version)
            assertArrayEquals(data, strip.bytes)
            assertEquals(listOf(0L, 500L, 9000L, 45000L), strip.timestampsMs)
            assertEquals(6, strip.cols)
            repeat(3) { i ->
                val call = server.takeRequest()
                val body = Wire.parse(call.body!!.toByteArray()).asJsonObject
                assertEquals("grant", body.string("fileId"))
                assertEquals(version.json(), body["fileVersion"])
                if (i < 2) {
                    assertEquals("/v1/media/thumbnail", call.target)
                    body.exactly("fileId", "fileVersion", "maxSize")
                    assertEquals(320, body["maxSize"].asInt)
                } else {
                    assertEquals("/v1/media/filmstrip", call.target)
                    body.exactly("fileId", "fileVersion")
                }
            }
            assertThrows(MediaVersionMismatchException::class.java) { lan.thumbnail("grant", version) }
            assertThrows(MediaVersionMismatchException::class.java) { lan.filmstrip("grant", version) }
            assertThrows(IOException::class.java) { lan.thumbnail("grant", version) }
            repeat(2) { assertThrows(IOException::class.java) { lan.filmstrip("grant", version) } }
            assertThrows(IOException::class.java) { lan.thumbnail("grant", version) }
            assertEquals(403, assertThrows(LanFailure::class.java) { lan.thumbnail("grant", version) }.status)
            assertThrows(MediaVersionMismatchException::class.java) { lan.filmstrip("grant", version) }
        }
    }

    @Test fun filmstripSupportsAdaptiveGlobalAndWindowedChunkWireContracts() {
        start()
        val version = fileVersion()
        val data = byteArrayOf(-1, -40, -5, -1, -39)
        val common = """"fileId":"grant","fileVersion":${version.canonical},"contentType":"image/jpeg","dataBase64Url":"${data.base64Url()}""""
        val global = """{$common,"durationMs":7200000,"frameWidth":120,"frameHeight":68,"cols":10,"rows":12,"timestampsMs":[0,60000,120000]}"""
        val chunk = """{$common,"durationMs":7200000,"frameWidth":120,"frameHeight":68,"cols":10,"rows":6,"timestampsMs":[300000,305000,310000]}"""
        enqueue("1", global)
        enqueue("1", chunk)
        api().use { lan ->
            val first = lan.filmstrip("grant", version)
            assertEquals(7_200_000L, first.durationMs)
            assertEquals(120, first.frameWidth)
            assertEquals(10, first.cols)
            assertEquals(12, first.rows)
            val second = lan.filmstrip("grant", version, frameCount = 60, frameWidth = 120, startMs = 300_000L, endMs = 600_000L)
            assertEquals(7_200_000L, second.durationMs)
            assertEquals(listOf(300_000L, 305_000L, 310_000L), second.timestampsMs)

            val firstReq = Wire.parse(server.takeRequest().body!!.toByteArray()).asJsonObject
            firstReq.exactly("fileId", "fileVersion")
            val secondReq = Wire.parse(server.takeRequest().body!!.toByteArray()).asJsonObject
            secondReq.exactly("fileId", "fileVersion", "frameCount", "frameWidth", "startMs", "endMs")
            assertEquals(60, secondReq["frameCount"].asInt)
            assertEquals(120, secondReq["frameWidth"].asInt)
            assertEquals(300_000L, secondReq["startMs"].asLong)
            assertEquals(600_000L, secondReq["endMs"].asLong)

            // Reject partial or inverted window bounds before touching the wire.
            assertThrows(InvalidResponse::class.java) { lan.filmstrip("grant", version, startMs = 100L) }
            assertThrows(InvalidResponse::class.java) { lan.filmstrip("grant", version, endMs = 100L) }
            assertThrows(InvalidResponse::class.java) { lan.filmstrip("grant", version, startMs = 600_000L, endMs = 600_000L) }
            assertThrows(InvalidResponse::class.java) { lan.filmstrip("grant", version, startMs = 600_000L, endMs = 300_000L) }
            assertEquals(2, server.requestCount)
        }
    }

    @Test fun remoteDesktopFetchesStandaloneEndpointAndValidatesFields() {
        start()
        enqueue("1", """{"sunshineInstalled":true,"sunshineRunning":true,"sunshinePort":47984,"hostAddress":"192.168.8.103","moonlightUri":"moonlight://192.168.8.103:47984"}""")
        enqueue("1", """{"sunshineInstalled":true,"sunshineRunning":false,"sunshinePort":0,"hostAddress":"192.168.8.103","moonlightUri":""}""")
        api().use { lan ->
            val desktop = runBlocking { lan.remoteDesktop() }
            assertEquals(RemoteDesktop(true, true, 47984, "192.168.8.103", "moonlight://192.168.8.103:47984"), desktop)
            assertTrue(desktop.canLaunch)
            val request = server.takeRequest()
            assertEquals("GET", request.method)
            assertEquals("/v1/remote-desktop", request.target)
            assertThrows(InvalidResponse::class.java) { runBlocking { lan.remoteDesktop() } }
        }
    }

    @Test fun stalePooledGetRetriesOnceOnFreshSocketWhileMutationsNeverRetry() {
        val sockets = CopyOnWriteArrayList<java.net.Socket>()
        server.serverSocketFactory = object : javax.net.ServerSocketFactory() {
            override fun createServerSocket() = object : java.net.ServerSocket() {
                override fun accept() = super.accept().also { sockets.add(it) }
            }
            override fun createServerSocket(port: Int) = java.net.ServerSocket(port)
            override fun createServerSocket(port: Int, backlog: Int) = java.net.ServerSocket(port, backlog)
            override fun createServerSocket(port: Int, backlog: Int, address: InetAddress) =
                java.net.ServerSocket(port, backlog, address)
        }
        start()
        val diagCalls = java.util.concurrent.atomic.AtomicInteger()
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.target == "/v1/diagnostics") {
                    return when (val n = diagCalls.incrementAndGet()) {
                        1 -> MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1")
                            .body("""{"activeShares":1,"mdns":true}""").build()
                        2 -> {
                            // Kill the pooled HTTP/2 socket before writing any response headers.
                            sockets.first().close()
                            MockResponse.Builder().code(500).build()
                        }
                        3 -> MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1")
                            .body("""{"activeShares":2,"mdns":true}""").build()
                        else -> MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1")
                            .body("""{"activeShares":$n,"mdns":true}""").build()
                    }
                }
                if (request.target == "/v1/playback/progress" && request.method == "PUT") {
                    // Kill the pooled HTTP/2 socket mid-mutation; PUT must NEVER auto-retry.
                    sockets.last().close()
                    return MockResponse.Builder().code(500).build()
                }
                return MockResponse.Builder().code(404).build()
            }
        }
        api().use { lan ->
            assertEquals(1, lan.diagnostics().activeShares)
            assertEquals(1, sockets.size)
            // Pooled socket dies on GET #2 -> DirectClient evicts and retries ONCE on fresh socket #2.
            assertEquals(2, lan.diagnostics().activeShares)
            assertEquals(2, sockets.size)
            assertEquals(3, diagCalls.get())
            // Explicit idle eviction forces a brand-new verified TLS 1.3 socket on the next request.
            lan.evictIdleConnections()
            assertEquals(4, lan.diagnostics().activeShares)
            assertEquals(3, sockets.size)
            // Mutations (PUT/POST) must NEVER auto-retry on a dead pooled socket.
            assertThrows(IOException::class.java) {
                lan.savePlaybackProgress("videos", "film.mp4", fileVersion(), 100L, 1000L)
            }
            assertEquals(3, sockets.size)
        }
    }

    @Test fun protocolErrorStreamResetDoesNotRetryWhileRefusedStreamRetriesOnce() {
        start()
        enqueue("1", """{"activeShares":1,"mdns":true}""")
        server.enqueue(MockResponse.Builder()
            .onResponseStart(mockwebserver3.SocketEffect.CloseStream(1)) // HTTP/2 PROTOCOL_ERROR
            .build())
        enqueue("1", """{"activeShares":3,"mdns":true}""")
        server.enqueue(MockResponse.Builder()
            .onResponseStart(mockwebserver3.SocketEffect.CloseStream(7)) // HTTP/2 REFUSED_STREAM
            .build())
        enqueue("1", """{"activeShares":5,"mdns":true}""")
        api().use { lan ->
            // Warm the pooled HTTP/2 connection.
            assertEquals(1, lan.diagnostics().activeShares)
            assertEquals(1, server.requestCount)
            // PROTOCOL_ERROR (code 1) before headers MUST NOT trigger a stale-socket retry.
            val err = assertThrows(okhttp3.internal.http2.StreamResetException::class.java) { lan.diagnostics() }
            assertEquals(okhttp3.internal.http2.ErrorCode.PROTOCOL_ERROR, err.errorCode)
            assertEquals(2, server.requestCount)
            // Warm a fresh pooled connection, then REFUSED_STREAM (code 7) retries once and succeeds.
            assertEquals(3, lan.diagnostics().activeShares)
            assertEquals(3, server.requestCount)
            assertEquals(5, lan.diagnostics().activeShares)
            assertEquals(5, server.requestCount)
        }
    }

    @Test fun progressQueriesAreEncodedAndPutRequiresNoContent() {
        start()
        val path = "电影/A +&%#1.mp4"
        val version = fileVersion()
        enqueue("0", """{"shareId":"movie","relativePath":"$path","positionMs":321,"durationMs":999,"updatedAt":"2026-12-01T00:00:00Z","fileVersion":${version.canonical}}""")
        server.enqueue(MockResponse.Builder().code(204).build())
        enqueue("0")
        server.enqueue(MockResponse.Builder().code(404).build())
        api().use {
            assertEquals(321L, it.getPlaybackProgress("movie", path)?.positionMs)
            val get = server.takeRequest()
            assertEquals("GET", get.method)
            assertEquals("/v1/playback/progress?shareId=movie&relativePath=%E7%94%B5%E5%BD%B1%2FA%20%2B%26%25%231.mp4", get.target)
            it.savePlaybackProgress("movie", path, version, 345, 999)
            val put = server.takeRequest()
            assertEquals("PUT", put.method)
            val payload = Wire.parse(put.body!!.toByteArray()).asJsonObject
            assertEquals(path, payload.string("relativePath"))
            assertEquals(version.json(), payload.getAsJsonObject("fileVersion"))
            assertEquals(345, payload["positionMs"].asLong)
            assertThrows(LanFailure::class.java) { it.savePlaybackProgress("movie", path, version, 222, 999) }
            assertNull(it.getPlaybackProgress("movie", path))
        }
    }

    @Test fun mediaStopHasABoundedDeadlineAndCanBeCancelledEarlier() {
        start()
        api().use { api ->
            repeat(2) { server.enqueue(MockResponse.Builder().code(204).headersDelay(5, TimeUnit.SECONDS).build()) }
            runBlocking {
                val stop = launch(Dispatchers.Default) { withCall { api.stopPlayback("old", it) } }
                assertEquals("/v1/media/stop", server.takeRequest(4, TimeUnit.SECONDS)?.target)
                withTimeout(1_000) { stop.cancelAndJoin() }
            }
            val start = System.nanoTime()
            assertThrows(IOException::class.java) { api.stopPlayback("current") }
            assertTrue(System.nanoTime() - start < TimeUnit.SECONDS.toNanos(3))
            assertEquals(2, server.requestCount)
        }
    }

    @Test fun cancellingPreviewCoroutinesInterruptsBlockingStreamsAndKeepsBrowserUsable() {
        start()
        api().use { api ->
            for (route in listOf("thumbnail", "filmstrip")) {
                server.enqueue(MockResponse.Builder().body("{}").bodyDelay(6, TimeUnit.SECONDS).build())
                runBlocking {
                    val fetch = launch(Dispatchers.Default) {
                        request { call ->
                            if (route == "thumbnail") api.thumbnail("id", fileVersion(), call = call)
                            else api.filmstrip("id", fileVersion(), call = call)
                        }
                    }
                    assertEquals("/v1/media/$route", server.takeRequest(4, TimeUnit.SECONDS)?.target)
                    withTimeout(2_000) { fetch.cancelAndJoin() }
                }
            }
            enqueue("1", """{"activeShares":1,"mdns":false}""")
            assertEquals(Diagnostics(1, false), api.diagnostics())
        }
    }

    @Test fun individualMediaCancellationResetsStreamAndPostsControlWithoutClosingConnection() {
        start()
        val executor = Executors.newSingleThreadExecutor()
        try {
            api().use { lan ->
                for (route in listOf("original-range", "tail-read", "fmp4-get", "hls-get")) {
                    server.enqueue(MockResponse.Builder().body("{}").bodyDelay(6, TimeUnit.SECONDS).build())
                    server.enqueue(MockResponse.Builder().code(204).build())
                    val call = MediaCall()
                    val pending = executor.submit<Boolean> {
                        try {
                            when (route) {
                                "original-range" -> lan.originalRange("id", fileVersion(), 0, 8, call)
                                "tail-read" -> lan.tailRead("id", fileVersion(), 8, call)
                                "fmp4-get" -> lan.pullFmp4Segment("session", 1, call)
                                else -> lan.getHlsSegment("session", "s1", call)
                            }
                            false
                        } catch (_: IOException) { true }
                    }
                    val read = checkNotNull(server.takeRequest(4, TimeUnit.SECONDS))
                    assertEquals("/v1/media/$route", read.target)
                    assertEquals(call.id, Wire.parse(read.body!!.toByteArray()).asJsonObject.string("requestId"))
                    lan.cancel(call)
                    assertTrue(pending.get(2, TimeUnit.SECONDS))
                    val cancel = checkNotNull(server.takeRequest(4, TimeUnit.SECONDS))
                    assertEquals("/v1/media/cancel", cancel.target)
                    val body = Wire.parse(cancel.body!!.toByteArray()).asJsonObject
                    assertEquals("control", body.string("lane"))
                    assertEquals(call.id, body.getAsJsonObject("payload").string("targetRequestId"))
                }
                enqueue("1", """{"mdns":true,"activeShares":1,"token":"secret"}""")
                assertEquals(Diagnostics(1, true), lan.diagnostics())
            }
        } finally { executor.shutdownNow() }
    }

    @Test fun validatedRangeAbortAndWrongBinding() {
        start()
        val version = fileVersion()
        fun response(id: String, body: String) = enqueue("0",
            """{"version":1,"messageId":"m","requestId":"$id","lane":"playback","payload":$body}""")
        val bytes = """{"kind":"original_bytes","fileId":"grant","fileVersion":${version.canonical},"offset":"100","dataBase64Url":"AQID"}"""
        response("r1", bytes)
        response("r2", """{"kind":"media_abort","code":"version_mismatch","fileId":"grant"}""")
        response("r3", bytes.replace(version.canonical, fileVersion(322).canonical))
        response("wrong", bytes)
        response("r5", bytes.replace("AQID", "AQ"))
        api().use { api ->
            fun read(id: String) = api.originalRange("grant", version, 100, 3, id)
            assertArrayEquals(byteArrayOf(1, 2, 3), read("r1"))
            assertThrows(MediaVersionMismatchException::class.java) { read("r2") }
            assertThrows(MediaVersionMismatchException::class.java) { read("r3") }
            assertThrows(IOException::class.java) { read("r4") }
            assertThrows(IOException::class.java) { read("r5") }
        }
    }

    @Test fun sidecarDiscoveryAndRawWebVttUsePlainPostWithVersionAndNoQuery() {
        start()
        val video = fileVersion()
        val sub = fileVersion(123)
        val vtt = "WEBVTT\n\n00:00.000 --> 00:04.000\n外部字幕\n"
        val metadata = """{"fileId":"sub","fileVersion":${sub.canonical},"name":"Movie.zh.srt","format":"srt","language":"zh"}"""
        enqueue("1", """{"sidecars":[$metadata]}""")
        server.enqueue(MockResponse.Builder().addHeader("Content-Type", "text/vtt; charset=utf-8").body(vtt).build())
        server.enqueue(MockResponse.Builder().code(404).body("not found").build())
        server.enqueue(MockResponse.Builder().addHeader("Content-Type", "text/html").body(vtt).build())
        api().use { client ->
            fun checkPost(path: String, id: String, version: FileVersion) {
                val request = server.takeRequest()
                assertEquals("POST", request.method)
                assertEquals("/v1/media/$path", request.target)
                val fields = Wire.parse(request.body!!.toByteArray()).asJsonObject
                fields.exactly("fileId", "fileVersion")
                assertEquals(id, fields.string("fileId"))
                assertEquals(version.json(), fields["fileVersion"])
            }
            val sidecar = client.sidecars("video", video).single()
            assertEquals(Sidecar("sub", sub, "Movie.zh.srt", "zh", "srt"), sidecar)
            checkPost("sidecars", "video", video)
            assertEquals(vtt, client.sidecarVtt(sidecar))
            checkPost("sidecar-vtt", "sub", sub)
            assertTrue(client.sidecars("video", video).isEmpty())
            assertThrows(InvalidResponse::class.java) { client.sidecarVtt(sidecar) }
        }
    }

    @Test fun probeAndSubtitleUsePlainBoundResponsesAndStrictBase64Url() {
        start()
        val version = fileVersion()
        val text = "WEBVTT\n\n00:01.200 --> 00:02.000\n字幕 🎬\n"
        val encoded = text.toByteArray().base64Url()
        val response = """{"fileId":"grant","fileVersion":${version.canonical},"trackId":"3","contentType":"text/vtt","dataBase64Url":"$encoded"}"""
        enqueue("0", """{"container":"mkv","durationMs":3000,"bitrate":321,"tracks":[
            {"index":1,"codec_type":"audio","codec_name":"aac","language":"eng"},
            {"index":3,"codec_type":"subtitle","codec_name":"subrip","language":"zho","subtitleKind":"text"},
            {"index":4,"codec_type":"subtitle","codec_name":"hdmv_pgs_subtitle","subtitleKind":"bitmap"}]}""")
        enqueue("0", response)
        enqueue("0", response.replace("grant", "other"))
        enqueue("0", response.replace(version.canonical, fileVersion(111).canonical))
        val invalid = listOf(response.replace("\"3\"", "\"4\""), response.replace("text/vtt", "image/jpeg"),
            response.replace(encoded, "$encoded="), response.replace(encoded, "_w"), response.dropLast(1) + ""","extra":1}""")
        invalid.forEach { enqueue("0", it) }
        api().use { client ->
            assertEquals(listOf(Track(1, "audio", "aac", "eng"), Track(3, "subtitle", "subrip", "zho", "text"),
                Track(4, "subtitle", "hdmv_pgs_subtitle", null, "bitmap")), client.probeMedia("grant", version).tracks)
            server.takeRequest()
            fun fetch() = client.subtitle("grant", version, "3")
            assertEquals(text, fetch())
            val call = server.takeRequest()
            assertEquals("/v1/media/subtitle", call.target)
            val fields = Wire.parse(call.body!!.toByteArray()).asJsonObject
            fields.exactly("fileId", "fileVersion", "trackId")
            assertEquals("grant", fields.string("fileId"))
            assertEquals(version.json(), fields["fileVersion"])
            assertEquals("3", fields.string("trackId"))
            repeat(2) { assertThrows(MediaVersionMismatchException::class.java) { fetch() } }
            repeat(invalid.size) { assertThrows(IOException::class.java) { fetch() } }
        }
    }

    @Test fun startsAndPullsAreBoundToLaneSequenceAndDelivery() {
        start()
        val time = """{"originalDurationMs":9999,"originalPositionMs":500,"windowStartPtsMs":500,"windowEndPtsMs":1500,"segmentStartPtsMs":500}"""
        val fragment = """{"kind":"fmp4_segment","sessionId":"active","segmentType":"init","sequence":0,"isLast":false,"timeline":$time,"dataBase64Url":"AQ"}"""
        val playlist = """{"kind":"hls_playlist","sessionId":"active","timeline":$time,"segments":[{"segmentId":"one","ready":true,"startPtsMs":500,"durationMs":1000}]}"""
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val value = Wire.parse(request.body!!.toByteArray()).asJsonObject
                if (request.target.endsWith("hls-playlist")) return MockResponse.Builder().body(playlist).build()
                if (request.target.endsWith("/stop")) return MockResponse.Builder().code(204).build()
                val payload = value.getAsJsonObject("payload")
                val reply = when (request.target) {
                    "/v1/media/start" -> if (payload.getAsJsonObject("delivery").string("format") == "hls") playlist else fragment
                    "/v1/media/fmp4-get" -> fragment.replace("init", "media").replace("sequence\":0", "sequence\":1")
                    "/v1/media/position" -> payload.toString()
                    else -> """{"kind":"hls_segment","sessionId":"active","segmentId":"one","dataBase64Url":"Ag"}"""
                }
                value.add("payload", Wire.parse(reply.toByteArray()))
                return MockResponse.Builder().body(value.toString()).build()
            }
        }
        api().use {
            val request = StartRequest("grant", fileVersion(), 500, Quality.HD)
            val initial = it.startPlayback(request) as Fragment
            assertEquals(0, initial.sequence)
            val envelope = Wire.parse(server.takeRequest().body!!.toByteArray()).asJsonObject
            assertEquals("playback", envelope.string("lane"))
            val fields = envelope.getAsJsonObject("payload")
            assertEquals(500, fields["targetPtsMs"].asLong)
            assertEquals("default", fields.string("audioTrack"))
            assertEquals("none", fields.string("subtitleTrack"))
            assertTrue(fields.getAsJsonObject("delivery")["sequential"].asBoolean)
            assertEquals(1, it.pullFmp4Segment("active", 1).sequence)
            assertThrows(IOException::class.java) { it.pullFmp4Segment("active", 2) }
            assertThrows(IOException::class.java) { it.pullFmp4Segment("old", 1) }
            repeat(3) { server.takeRequest() }
            val hls = it.startPlayback(request.copy(hls = true, quality = Quality.AUTO,
                audioTrack = "2", subtitleTrack = "4")) as Playlist
            val start = Wire.parse(server.takeRequest().body!!.toByteArray()).asJsonObject.getAsJsonObject("payload")
            assertEquals("auto", start.string("quality"))
            assertEquals("2", start.string("audioTrack"))
            assertEquals("4", start.string("subtitleTrack"))
            val delivery = start.getAsJsonObject("delivery")
            assertEquals("session", delivery.string("scope"))
            assertFalse(delivery["prepopulate"].asBoolean)
            assertEquals(hls, it.getHlsPlaylist("active"))
            assertArrayEquals(byteArrayOf(2), it.getHlsSegment("active", "one"))
            assertEquals(hls.timeline, it.reportPosition("active", hls.timeline))
            it.stopPlayback("active")
        }
    }
    private fun DirectClient.fetch() = execute("GET", "/v1/diagnostics", null)
    private fun enqueue(epoch: String, body: String = "{}") {
        server.enqueue(MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", epoch).body(body).build())
    }

    @After fun tearDown() {
        if (::guard.isInitialized) guard.close()
        server.close()
    }

    @Test fun mutualTlsAndEvidenceHeadersWithMonotonicEpoch() {
        start()
        for (epoch in listOf("1", "1", "4", "3", "bad")) enqueue(epoch)
        client().use { client ->
            assertEquals(1L, client.fetch().epoch)
            val request = server.takeRequest()
            assertEquals("HTTP/2", request.version)
            assertEquals(TlsVersion.TLS_1_3, request.handshake!!.tlsVersion)
            assertEquals(phone.pin, request.handshake!!.peerCertificates.single().publicKey.encoded.sha256().hex())
            assertEquals("interfaces,routes,no-proxy,no-redirect", request.headers["Pane-Direct-Evidence"])
            assertEquals("not_required", request.headers["Pane-LAN-Permission"])
            assertTrue(request.headers["Pane-Client-Endpoint"]!!.matches(Regex("127[.]0[.]0[.]1:[0-9]+")))
            assertEquals("127.0.0.1:" + server.port, request.headers["Pane-Server-Endpoint"])
            assertEquals(1L, client.fetch().epoch)
            assertEquals(4L, client.fetch().epoch)
            assertThrows(IOException::class.java) { client.fetch() }
            assertThrows(IOException::class.java) { client.fetch() }
            assertEquals(listOf(1L, 4L), epochs)
        }
    }

    @Test fun pairingOnlyPersistsAfterPinnedPcConfirmation() {
        start()
        val qr = invite(host)
        val expected = server.confirmPairing(host, phone, qr)
        var displayed: String? = null
        var saved = false
        PairingClient(phone, guard, qr) { id, _, pin, _, key ->
            assertEquals("pc", id)
            assertEquals(host.pin, pin)
            assertEquals(expected.get().first, displayed)
            assertArrayEquals(expected.get().second, key)
            saved = true
        }.use { pairing ->
            pairing.pair("PC") { assertFalse(saved); displayed = it }
            assertThrows(IllegalStateException::class.java) { pairing.pair("PC") { fail() } }
        }
        assertTrue(saved)
        assertEquals(2, server.requestCount)
    }

    @Test fun wrongLeafPinAndPausedPathDeliverNoRequests() {
        start()
        enqueue("1")
        client(phone.pin).use { assertThrows(HostKeyChangedException::class.java) { it.fetch() } }
        guard.changed { Evidence(vpn = false) }
        client().use { assertThrows(IOException::class.java) { it.fetch() } }
        assertEquals(0, server.requestCount)
    }

    @Test fun http11NeverReceivesBusinessRequest() {
        start(h2 = false)
        enqueue("1")
        client().use { assertThrows(IOException::class.java) { it.fetch() } }
        assertEquals(0, server.requestCount)
    }

    @Test fun refusesTls12AtHandshake() {
        val listener = SSLServerSocketFactory.getDefault().createServerSocket(0, 1, loop) as SSLServerSocket
        listener.enabledProtocols = arrayOf("TLSv1.2")
        guard = loopbackGuard(listener.localPort)
        val executor = Executors.newSingleThreadExecutor()
        try {
            val accepted = executor.submit<Boolean> {
                (listener.accept() as SSLSocket).use {
                    try { it.startHandshake(); true } catch (_: SSLException) { false }
                }
            }
            client().use { assertThrows(IOException::class.java) { it.fetch() } }
            assertFalse(accepted.get(4, TimeUnit.SECONDS))
        } finally { listener.close(); executor.shutdownNow() }
    }

    @Test fun rejectsMalformedAndOversizedBodies() {
        start()
        enqueue("1", """{"a":1,"a":1}""")
        enqueue("1", " ".repeat(2 * 1024 * 1024 + 1))
        client().use {
            assertThrows(IOException::class.java) { it.fetch() }
            assertThrows(IOException::class.java) { it.fetch() }
        }
    }

    @Test fun errorStatusSurvivesEmptyOrNonJsonBodies() {
        start()
        client().use { client ->
            for ((status, text) in listOf(400 to "", 403 to "Forbidden\n", 413 to "", 429 to "Busy", 204 to "")) {
                server.enqueue(MockResponse.Builder().code(status).body(text).build())
                val reply = client.fetch()
                assertEquals(status, reply.status)
                assertNull(reply.body)
            }
            server.enqueue(MockResponse.Builder().code(409).body("""{"code":"idempotency_conflict"}""").build())
            val conflict = client.fetch()
            assertEquals(409, conflict.status)
            assertEquals("idempotency_conflict", conflict.body!!.asJsonObject.string("code"))
            for (bad in listOf("", "Forbidden", """{"code":1,"code":2}""")) {
                server.enqueue(MockResponse.Builder().code(200).body(bad).build())
                val error = assertThrows(IOException::class.java) { client.fetch() }
                assertEquals("Invalid response JSON", error.message)
            }
        }
    }

    @Test fun unchangedRechecksKeepInFlightPinnedRequestsAlive() {
        start()
        val pool = Executors.newSingleThreadExecutor()
        try {
            client().use { client ->
                server.enqueue(MockResponse.Builder().body("{}").bodyDelay(300, TimeUnit.MILLISECONDS).build())
                val response = pool.submit<Int> { client.fetch().status }
                assertNotNull(server.takeRequest(3, TimeUnit.SECONDS))
                repeat(4) { guard.reevaluate { verifiedEvidence("127.0.0.1", 8) } }
                assertEquals(200, response.get(3, TimeUnit.SECONDS))
            }
        } finally { pool.shutdownNow() }
    }

    @Test fun cancellationClosesActiveStreamsAndPreventsReuse() {
        start()
        val pool = Executors.newSingleThreadExecutor()
        try {
            client().use { c ->
                for (revoke in listOf(false, true)) {
                    server.enqueue(MockResponse.Builder().body("{}").bodyDelay(4, TimeUnit.SECONDS).build())
                    val blocked = pool.submit<Boolean> {
                        try { c.fetch(); false } catch (_: IOException) { true }
                    }
                    assertNotNull(server.takeRequest(3, TimeUnit.SECONDS))
                    if (revoke) c.close() else guard.pause()
                    assertTrue(blocked.get(2, TimeUnit.SECONDS))
                    assertThrows(IOException::class.java) { c.fetch() }
                    guard.changed { verifiedEvidence("127.0.0.1", 8) }
                }
                assertThrows(IOException::class.java) { c.fetch() }
            }
        } finally { pool.shutdownNow() }
    }
}
