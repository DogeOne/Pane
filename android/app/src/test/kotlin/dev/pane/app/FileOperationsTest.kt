package dev.pane.app

import androidx.room.Room
import android.content.ContentProvider
import android.content.ContentUris
import android.content.ContentValues
import android.database.Cursor
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.provider.MediaStore
import com.google.gson.JsonObject
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationAuthToken
import dev.pane.app.auth.Prompt
import dev.pane.app.data.*
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.BusinessClient
import dev.pane.app.transport.InvalidResponse
import dev.pane.app.ui.locate
import dev.pane.app.ui.TemporaryOpens
import dev.pane.app.ui.Transfer
import dev.pane.app.transfer.TransferQueue
import dev.pane.app.ui.saveDownload
import dev.pane.app.ui.transferGroups
import kotlinx.coroutines.*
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
import org.robolectric.shadows.ShadowContentResolver
import org.robolectric.util.ReflectionHelpers
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.IOException
import java.net.InetAddress
import java.time.Instant
import java.util.concurrent.TimeUnit

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class FileOperationsTest {
    private val db = Room.inMemoryDatabaseBuilder(RuntimeEnvironment.getApplication(), PaneDatabase::class.java)
        .allowMainThreadQueries().build()
    private val repo = PaneRepository(db, testProtector()) { 100L }
    private val server = MockWebServer()
    private val host = DeviceIdentity.generate()
    private val version = fileVersion(4)
    private val entry = Entry("grant", version, "clip.bin", false, Instant.parse("2030-01-01T00:00:00Z"))
    private val folder = SharePath("movies", "inbox")
    private val destination = folder.child(entry.name)
    private val data = ByteArray(524288 + 7) { (it * 73).toByte() }
    private lateinit var guard: dev.pane.app.netguard.DirectPathGuard
    private lateinit var business: BusinessClient
    private lateinit var api: PaneLanApi

    @Before fun start() {
        repo.paired("pc", "Desktop", host.pin, null, ByteArray(32))
        server.useHttps(serverTls(host, repo.identity))
        server.requireClientAuth()
        server.start(InetAddress.getByName("127.0.0.1"), 0)
        guard = loopbackGuard(server.port)
        business = BusinessClient.connect(repo, "pc", guard) {}
        api = PaneLanApi(business)
    }

    @After fun close() {
        api.close()
        guard.close()
        server.close()
        db.close()
    }

    private fun json(text: String) = Wire.parse(text.encodeToByteArray()).asJsonObject
    private fun dispatch(response: (JsonObject) -> JsonObject) {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                if (request.target == "/v1/files/resolve") return MockResponse.Builder().code(404).build()
                val payload = response(envelope.getAsJsonObject("payload"))
                val result = MockResponse.Builder()
                if (payload.string("kind") == "file_error") {
                    envelope.addProperty("lane", "control")
                    result.code(403)
                }
                envelope.add("payload", payload)
                return result.body(envelope.toString()).build()
            }
        }
    }

    private fun take(path: String, lane: String): JsonObject {
        val recorded = checkNotNull(server.takeRequest(3, TimeUnit.SECONDS))
        assertEquals("/v1/files/$path", recorded.target)
        val bytes = recorded.body!!.toByteArray()
        val envelope = Wire.parse(bytes).asJsonObject
        assertArrayEquals(Wire.canonical(envelope), bytes)
        assertEquals(lane, envelope.string("lane"))
        return envelope.getAsJsonObject("payload")
    }

    private fun record(fields: JsonObject, state: String = "succeeded") = JsonObject().apply {
        addProperty("kind", "record")
        add("binding", fields["binding"])
        addProperty("state", state)
    }

    private fun binding(payload: JsonObject, op: String, canonical: String) {
        val value = payload.getAsJsonObject("binding")
        value.exactly("idempotencyKey", "deviceId", "opType", "payloadDigest", "issuedAt", "ttlSeconds")
        assertEquals(repo.identity.id, value.string("deviceId"))
        assertEquals(op, value.string("opType"))
        assertEquals("1970-01-01T00:01:40Z", value.string("issuedAt"))
        assertEquals(if (op == "upload_commit") 3600 else 300, value["ttlSeconds"].asInt)
        assertEquals(canonical.encodeToByteArray().sha256().hex(), value.string("payloadDigest"))
        val row = checkNotNull(db.state().ledger("pc", value.string("idempotencyKey")))
        assertEquals(value.string("payloadDigest"), row.payloadDigestSha256)
        assertEquals(LedgerState.SUCCEEDED, row.state)
    }

    @Test fun organizeHashesDestinationAndActualSourceForAllFourOperations() {
        dispatch { record(it) }
        val target = SharePath("movies", "电影/New.mp4")
        val old = SharePath("movies", "电影/Old.mp4")
        for (op in Organize.entries) {
            val mkdir = op == Organize.MKDIR
            api.organize(op, target, if (mkdir) null else old)
            val body = take("organize", "control")
            assertEquals("organize", body.string("kind"))
            assertEquals(target.json(), body["destination"])
            assertEquals(if (mkdir) null else old.json(), body["source"])
            val args = if (mkdir) "{}" else """{"source":{"relativePath":"电影/Old.mp4","shareId":"movies"}}"""
            val name = op.name.lowercase()
            binding(body, name, """{"arguments":$args,"opType":"$name","target":{"relativePath":"电影/New.mp4","shareId":"movies"}}""")
            if (op == Organize.RENAME) {
                val vectors = Wire.parse(File("../../shared/vectors/v1-interop.json").readBytes()).asJsonObject
                val rename = vectors.getAsJsonArray("idempotency").single { it.asJsonObject.string("name") == "rename" }
                assertEquals(rename.asJsonObject.string("sha256"), body.getAsJsonObject("binding").string("payloadDigest"))
            }
        }
        api.organize(Organize.MOVE, destination, sourceId = "grant")
        binding(take("organize", "control"), "move",
            """{"arguments":{"source":{"fileId":"grant"}},"opType":"move","target":{"relativePath":"inbox/clip.bin","shareId":"movies"}}""")
    }

    @Test fun unsuccessfulAndMismatchedReceiptsNeverReportSuccessOrRetry() {
        for (result in listOf("failed", "uncertain")) {
            dispatch { json("""{"kind":"receipt","state":"$result"}""") }
            val error = assertThrows(MutationFailure::class.java) { api.organize(Organize.MKDIR, folder) }
            assertEquals(result == "uncertain", error.uncertain)
            val key = take("organize", "control").getAsJsonObject("binding").string("idempotencyKey")
            assertEquals(result, db.state().ledger("pc", key)!!.state.name.lowercase())
        }
        dispatch { record(it).apply { getAsJsonObject("binding").addProperty("deviceId", "other") } }
        assertThrows(InvalidResponse::class.java) { api.organize(Organize.MKDIR, folder) }
        assertEquals(3, server.requestCount)
    }

    private fun uploadServer() = dispatch {
        when (it.string("kind")) {
            "upload" -> json("""{"kind":"upload_ready","uploadId":"u_1","verifiedBytes":"0"}""")
            "upload_chunk" -> {
                val next = it.string("offset").toLong() + it.string("dataBase64Url").decodeUrl().size
                json("""{"kind":"upload_ready","uploadId":"u_1","verifiedBytes":"${next}"}""")
            }
            else -> record(it)
        }
    }

    @Test fun uploadUsesBoundedUnpaddedChunksAndAllEffectiveCommitParameters() = runBlocking {
        uploadServer()
        val reported = mutableListOf<Long>()
        api.uploadFile(destination, { data.inputStream() }) { done, total -> if (total >= 0) reported.add(done) }
        assertEquals(listOf(0L, 524288L, data.size.toLong()), reported)
        val spec = take("upload/start", "transfer")
        val sha = data.sha256().hex()
        assertEquals(destination.json(), spec["destination"])
        assertEquals(data.size.toString(), spec.string("size"))
        assertEquals("keep_both", spec.string("collision"))
        assertEquals(sha, spec.string("sha256"))
        for (at in listOf(0, 524288)) {
            val request = take("upload/chunk", "transfer")
            val bytes = data.copyOfRange(at, minOf(data.size, at + 524288))
            assertEquals("upload_chunk", request.string("kind"))
            assertEquals("u_1", request.string("uploadId"))
            assertEquals(at.toString(), request.string("offset"))
            assertEquals(bytes.base64Url(), request.string("dataBase64Url"))
            assertEquals(bytes.sha256().hex(), request.string("sha256"))
        }
        val commit = take("upload/commit", "control")
        assertEquals(sha, commit.string("sha256"))
        assertEquals("u_1", commit.string("uploadId"))
        binding(commit, "upload_commit",
            """{"arguments":{"collision":"keep_both","sha256":"$sha","size":"${data.size}","uploadId":"u_1"},"opType":"upload_commit","target":{"relativePath":"inbox/clip.bin","shareId":"movies"}}""")
    }

    private suspend fun runBatch(queue: TransferQueue) = coroutineScope {
        queue.start(this, { PaneLanApi(BusinessClient.connect(repo, "pc", guard) {}) }, {}, {})
    }

    @Test fun lostCommitNeverRepeatsAndStatusUsesOnlyOriginalBinding() = runBlocking {
        uploadServer()
        val normal = server.dispatcher
        val status = java.util.concurrent.atomic.AtomicReference("unknown")
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.target) {
                "/v1/files/upload/commit" -> MockResponse.Builder()
                    .onResponseStart(mockwebserver3.SocketEffect.CloseStream(8)).build()
                "/v1/files/upload/status" -> when (val value = status.get()) {
                    "old" -> MockResponse.Builder().code(404).build()
                    "conflict" -> MockResponse.Builder().code(409).body("""{"code":"idempotency_conflict"}""").build()
                    else -> MockResponse.Builder().body("""{"state":"$value","fileId":"f","relativePath":"inbox/clip.bin"}""").build()
                }
                else -> normal.dispatch(request)
            }
        }
        var attempts = 0
        val queue = TransferQueue("pc", folder, Transfer("", true, count = 2)) { client, index, commit, _ ->
            if (index == 1) {
                if (++attempts == 1) throw IOException("before commit")
            } else client.uploadFile(destination, { byteArrayOf(42).inputStream() }, commit)
        }
        runBatch(queue)
        assertEquals(1, queue.uncertain)
        assertEquals(listOf(destination.relativePath), queue.reviewPaths)
        assertEquals(1, queue.failed)
        assertEquals(listOf(1), queue.remaining)
        runBatch(queue)
        assertEquals(2, attempts)
        assertEquals(3, server.requestCount)
        take("upload/start", "transfer")
        take("upload/chunk", "transfer")
        val binding = take("upload/commit", "control").getAsJsonObject("binding")
        val key = binding.string("idempotencyKey")
        assertEquals(LedgerState.UNCERTAIN, db.state().ledger("pc", key)!!.state)
        for (value in listOf("old", "conflict", "unknown", "uncertain", "pending", "succeeded")) {
            status.set(value)
            queue.checkResults(api)
            val request = checkNotNull(server.takeRequest(3, TimeUnit.SECONDS))
            assertEquals("POST", request.method)
            assertEquals("/v1/files/upload/status", request.target)
            val body = Wire.parse(request.body!!.toByteArray()).asJsonObject
            body.exactly("idempotencyKey", "payloadDigest", "ttlSeconds")
            for (field in body.keySet()) assertEquals(binding[field], body[field])
            assertEquals(3600, body["ttlSeconds"].asInt)
            assertTrue(queue.remaining.isEmpty())
            if (value != "succeeded") assertEquals(1, queue.uncertain)
        }
        assertEquals(2, queue.completed)
        assertEquals(LedgerState.SUCCEEDED, db.state().ledger("pc", key)!!.state)
        runBatch(queue)
        assertEquals(9, server.requestCount)
    }

    @Test fun malformedCommitRequiresCheckAndOnlyConfirmedFailureCanRetry() = runBlocking {
        uploadServer()
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.target) {
                "/v1/files/upload/commit" -> MockResponse.Builder().body("malformed").build()
                "/v1/files/upload/status" -> MockResponse.Builder().body("""{"state":"failed"}""").build()
                else -> normal.dispatch(request)
            }
        }
        val queue = TransferQueue("pc", folder, Transfer(entry.name, true)) { client, _, commit, _ ->
            client.uploadFile(destination, { byteArrayOf(1).inputStream() }, commit)
        }
        runBatch(queue)
        assertEquals(1, queue.uncertain)
        assertTrue(queue.remaining.isEmpty())
        queue.checkResults(api)
        assertEquals(1, queue.failed)
        assertEquals(listOf(0), queue.remaining)
        uploadServer()
        runBatch(queue)
        assertEquals(1, queue.completed)
    }

    @Test fun cancelledCommitKeepsBindingWhileChunkFailureIsRetryable() = runBlocking {
        uploadServer()
        val normal = server.dispatcher
        val dispatched = CompletableDeferred<Unit>()
        val release = java.util.concurrent.CountDownLatch(1)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.target == "/v1/files/upload/commit") {
                    dispatched.complete(Unit)
                    release.await(5, TimeUnit.SECONDS)
                }
                return normal.dispatch(request)
            }
        }
        val queue = TransferQueue("pc", folder, Transfer(entry.name, true)) { client, _, commit, _ ->
            client.uploadFile(destination, { byteArrayOf(42).inputStream() }, commit)
        }
        coroutineScope {
            queue.start(this, { PaneLanApi(BusinessClient.connect(repo, "pc", guard) {}) }, {}, {})
            withTimeout(5000) { dispatched.await() }
            queue.stop()
            release.countDown()
        }
        assertEquals(1, queue.uncertain)
        assertTrue(queue.remaining.isEmpty())
        dispatch { json("""{"kind":"upload_ready","uploadId":"u","verifiedBytes":"0"}""") }
        val chunk = TransferQueue("pc", folder, Transfer(entry.name, true)) { client, _, commit, _ ->
            client.uploadFile(destination, { byteArrayOf(1).inputStream() }, commit)
        }
        runBatch(chunk)
        assertEquals(1, chunk.failed)
        assertEquals(listOf(0), chunk.remaining)
    }

    @Test fun cancellationAndChangingDocumentStopBeforeCommit() = runBlocking {
        uploadServer()
        val job = launch {
            val active = coroutineContext.job
            api.uploadFile(destination, { data.inputStream() }) { done, size ->
                if (size > 0 && done > 0) active.cancel()
            }
        }
        job.join()
        assertTrue(job.isCancelled)
        assertEquals(2, server.requestCount)
        var pass = 0
        val failed = runCatching {
            api.uploadFile(destination, { byteArrayOf((++pass).toByte()).inputStream() })
        }.exceptionOrNull()
        assertTrue(failed is DigestMismatch)
        assertEquals(4, server.requestCount)
    }

    @Test fun largeUploadBatchesRotateAndCloseClientsWithoutResettingTheFileIndex() = runBlocking {
        val clients = mutableListOf<PaneLanApi>()
        val counts = mutableListOf<Int>()
        val indices = mutableListOf<Int>()
        transferGroups(457, {
            clients.lastOrNull()?.let { previous -> assertThrows(IOException::class.java) { previous.requireActive() } }
            PaneLanApi(BusinessClient.connect(repo, "pc", guard) {}).also { clients.add(it); counts.add(0) }
        }) { client, index ->
            assertSame(clients.last(), client)
            if (counts.last() == 0) {
                // Exercise the real upload protocol on the first file of each group.
                uploadServer()
                client.uploadFile(destination, { byteArrayOf(1).inputStream() })
            }
            counts[counts.lastIndex]++
            indices.add(index)
        }
        assertEquals((0 until 457).toList(), indices)
        assertEquals(listOf(200, 200, 57), counts)
        assertEquals(9, server.requestCount)
        assertTrue(runCatching { clients.last().requireActive() }.exceptionOrNull() is IOException)
    }

    private fun serveDownload(bytes: ByteArray, bad: String = "", reject: (JsonObject) -> String? = { null }) = dispatch { fields ->
        reject(fields)?.let { return@dispatch json("""{"kind":"file_error","code":"$it"}""") }
        val finish = fields.string("kind") == "finish_download"
        val offset = if (finish) 0 else fields.string("offset").toInt()
        val part = if (finish) bytes else bytes.copyOfRange(offset, minOf(bytes.size, offset + 524288))
        val digest = if (bad == (if (finish) "file" else "chunk")) "0".repeat(64) else part.sha256().hex()
        fields.apply {
            remove("length")
            addProperty("kind", if (finish) "download_complete" else "download_chunk")
            if (bad == "id") addProperty("fileId", "other")
            if (bad == "offset") addProperty("offset", "7")
            if (!finish) addProperty("dataBase64Url", part.base64Url())
            addProperty(if (finish) "wholeFileSha256" else "sha256", digest)
        }
    }

    @Test fun shareStagesOnlyVerifiedPhotoAndGrantsOneReadOnlyUri() = runBlocking {
        val app = RuntimeEnvironment.getApplication()
        val temporary = TemporaryOpens(app)
        val bytes = byteArrayOf(1, 2, 3, 4)
        val photo = entry.copy(name = "swiped.png")
        serveDownload(bytes, "file")
        val bad = runCatching { temporary.stagePhoto(api, photo) { error("no renewal") } }
        assertTrue(bad.exceptionOrNull() is DigestMismatch)
        serveDownload(bytes)
        val file = temporary.stagePhoto(api, photo) { error("no renewal") }
        assertArrayEquals(bytes, file.readBytes())
        val activity = org.robolectric.Robolectric.buildActivity(android.app.Activity::class.java).setup()
        try {
            // As in TransferServiceTest, AndroidX requires Android's '/' after the
            // canonical provider root even when the Robolectric host is Windows.
            val androidFile = object : File(file.path) {
                override fun getCanonicalPath() = parentFile!!.canonicalPath + "/" + name
            }
            temporary.share(activity.get(), androidFile)
            assertTrue(temporary.handedOff)
            val chooser = shadowOf(app).nextStartedActivity
            assertEquals(android.content.Intent.ACTION_CHOOSER, chooser.action)
            val send = checkNotNull(chooser.getParcelableExtra(android.content.Intent.EXTRA_INTENT, android.content.Intent::class.java))
            assertEquals(android.content.Intent.ACTION_SEND, send.action)
            assertEquals("image/png", send.type)
            assertEquals(android.content.Intent.FLAG_GRANT_READ_URI_PERMISSION, send.flags)
            assertEquals(1, send.clipData!!.itemCount)
            val uri = send.clipData!!.getItemAt(0).uri
            assertEquals("content", uri.scheme)
            assertEquals(uri, send.getParcelableExtra(android.content.Intent.EXTRA_STREAM, Uri::class.java))
        } finally {
            temporary.clear().join()
            activity.destroy()
        }
        assertFalse(file.exists())
    }

    @Test fun downloadsCheckVersionLengthsOffsetsAndEmptyFiles() = runBlocking {
        for (bytes in listOf(data, byteArrayOf())) {
            serveDownload(bytes)
            val out = ByteArrayOutputStream()
            val live = entry.copy(version = fileVersion(bytes.size.toLong()))
            val progress = mutableListOf<Long>()
            api.downloadFile(live, { out }, { out.toByteArray().inputStream() }) { done, _ -> progress.add(done) }
            assertArrayEquals(bytes, out.toByteArray())
            assertEquals(bytes.size.toLong(), progress.last())
            for (at in bytes.indices step 524288) {
                val request = take("download/chunk", "transfer")
                assertEquals("download", request.string("kind"))
                assertEquals(524288, request["length"].asInt)
                assertEquals(at.toString(), request.string("offset"))
                assertEquals(live.version.json(), request["fileVersion"])
            }
            assertEquals("finish_download", take("download/finish", "transfer").string("kind"))
        }
    }

    @Test fun expiryDuringChunkAndFinishKeepsVerifiedOffsetAndHashesTheSameStage() = runBlocking {
        val original = entry.copy(version = fileVersion(data.size.toLong()))
        serveDownload(data) {
            when {
                it.string("fileId") == "grant" && it.string("offset") == "524288" -> "file_id_expired"
                it.string("fileId") == "next1" && it.string("kind") == "finish_download" -> "file_id_expired"
                else -> null
            }
        }
        val out = ByteArrayOutputStream()
        val progress = mutableListOf<Long>()
        var opens = 0
        var reads = 0
        var renewals = 0
        api.downloadFile(original, { opens++; out }, { reads++; out.toByteArray().inputStream() },
            renew = { original.copy(fileId = "next${++renewals}") }) { done, _ -> progress.add(done) }
        assertEquals(listOf(0L, 524288L, data.size.toLong()), progress)
        assertArrayEquals(data, out.toByteArray())
        assertEquals(1, opens)
        assertEquals(1, reads)
        assertEquals(2, renewals)
        for ((id, offset) in listOf("grant" to "0", "grant" to "524288", "next1" to "524288",
            "next1" to null, "next2" to null)) {
            val request = take(if (offset == null) "download/finish" else "download/chunk", "transfer")
            assertEquals(id, request.string("fileId"))
            assertEquals(offset, request["offset"]?.asString)
            assertEquals(original.version.json(), request["fileVersion"])
        }
    }

    @Test fun nearExpiryRenewsBeforeReadingAndStillRejectsBadWholeFileDigest() = runBlocking {
        serveDownload(byteArrayOf(1, 2, 3, 4), "file")
        val out = ByteArrayOutputStream()
        val failure = runCatching {
            api.downloadFile(entry.copy(expiresAt = Instant.now().plusSeconds(5)), { out },
                { out.toByteArray().inputStream() }, renew = { entry.copy(fileId = "live") })
        }.exceptionOrNull()
        assertTrue(failure is DigestMismatch)
        assertEquals("live", take("download/chunk", "transfer").string("fileId"))
        assertEquals("live", take("download/finish", "transfer").string("fileId"))
    }

    @Test fun versionMismatchNeverResumesAndExplicitExpiryRetriesOnlyOnce() = runBlocking {
        for (scenario in listOf("version_mismatch", "changed", "expired_twice")) {
            val before = server.requestCount
            val out = ByteArrayOutputStream()
            var renewals = 0
            serveDownload(byteArrayOf(1, 2, 3, 4)) {
                if (it.string("kind") != "finish_download") null
                else if (scenario == "version_mismatch") scenario else "file_id_expired"
            }
            val failure = runCatching {
                api.downloadFile(entry, { out }, { error("Must not verify a rejected download") }, renew = {
                    renewals++
                    val pinned = if (scenario == "changed") version.copy(mtimeUnixNano = 33) else version
                    entry.copy(fileId = "fresh", version = pinned)
                })
            }.exceptionOrNull()
            if (scenario == "expired_twice") assertTrue(failure is LanFailure && failure.fileIdExpired)
            else assertTrue(failure is MediaVersionMismatchException)
            assertEquals(if (scenario == "version_mismatch") 0 else 1, renewals)
            assertEquals(if (scenario == "expired_twice") 3 else 2, server.requestCount - before)
            assertEquals(4, out.size())
        }
    }

    @Test fun rejectsBadChunkBadWholeFileTamperedStorageAndWrongIdentity() = runBlocking {
        for (bad in listOf("chunk", "file", "disk", "id", "offset")) {
            serveDownload(byteArrayOf(1, 2, 3, 4), bad)
            val out = ByteArrayOutputStream()
            val error = runCatching {
                api.downloadFile(entry, { out }, { if (bad == "disk") ByteArray(4).inputStream() else out.toByteArray().inputStream() })
            }.exceptionOrNull()
            when (bad) {
                "id" -> assertTrue(error is MediaVersionMismatchException)
                "offset" -> assertTrue(error is InvalidResponse)
                else -> assertTrue(error is DigestMismatch)
            }
            assertEquals(if (bad == "file" || bad == "disk") 4 else 0, out.size())
        }
    }

    @Test fun cancelledDownloadDoesNotFinishOrVerifyThePartialStage() = runBlocking {
        serveDownload(data)
        val job = launch {
            val active = coroutineContext.job
            api.downloadFile(entry.copy(version = fileVersion(data.size.toLong())), { ByteArrayOutputStream() },
                { error("No readback after cancellation") }) { done, _ -> if (done > 0) active.cancel() }
        }
        job.join()
        assertTrue(job.isCancelled)
        assertEquals(1, server.requestCount)
    }

    @Test fun pendingDownloadsPublishOnlyAfterReadbackAndFailuresRemoveTheRow() = runBlocking {
        val app = RuntimeEnvironment.getApplication()
        val resolver = shadowOf(app.contentResolver)
        val bytes = byteArrayOf(1, 2, 3, 4)
        val collection = MediaStore.Downloads.EXTERNAL_CONTENT_URI
        val published = mutableListOf<Uri>()
        val removed = mutableListOf<Uri>()
        val inserts = mutableListOf<ContentValues>()
        val store = object : ContentProvider() {
            override fun onCreate() = true
            override fun getType(uri: Uri) = "application/octet-stream"
            override fun query(uri: Uri, projection: Array<out String>?, selection: String?,
                               args: Array<out String>?, order: String?): Cursor? = null

            override fun insert(uri: Uri, values: ContentValues?): Uri {
                assertEquals(collection, uri)
                inserts.add(checkNotNull(values))
                return ContentUris.withAppendedId(uri, 70L + inserts.size)
            }

            override fun update(uri: Uri, values: ContentValues?, selection: String?, args: Array<out String>?): Int {
                assertEquals(0, values!!.getAsInteger(MediaStore.Downloads.IS_PENDING))
                published.add(uri)
                return 1
            }

            override fun delete(uri: Uri, selection: String?, args: Array<out String>?): Int {
                removed.add(uri)
                return 1
            }
        }
        ShadowContentResolver.registerProviderInternal(checkNotNull(collection.authority), store)
        for (index in 0..1) {
            val uri = ContentUris.withAppendedId(collection, 71L + index)
            val stage = ByteArrayOutputStream()
            resolver.registerOutputStream(uri, stage)
            resolver.registerInputStreamSupplier(uri) {
                assertTrue(published.isEmpty())
                stage.toByteArray().inputStream()
            }
            serveDownload(bytes, if (index == 0) "file" else "")
            val result = runCatching { api.saveDownload(app, entry) { _, _ -> } }
            if (index == 0) assertTrue(result.exceptionOrNull().toString(), result.exceptionOrNull() is DigestMismatch)
            else result.getOrThrow()
            val values = inserts.last()
            assertEquals(1, values.getAsInteger(MediaStore.Downloads.IS_PENDING))
            assertEquals("Download/Pane/", values.getAsString(MediaStore.Downloads.RELATIVE_PATH))
            assertEquals(entry.name, values.getAsString(MediaStore.Downloads.DISPLAY_NAME))
            assertArrayEquals(bytes, stage.toByteArray())
            if (index == 0) {
                assertTrue(published.isEmpty())
                assertEquals(listOf(uri), removed)
            } else {
                assertEquals(listOf(uri), published)
                assertFalse(uri in removed)
            }
        }
    }

    @Test fun legacyDownloadPublishesOnlyVerifiedFilesWithoutOverwriting() = runBlocking {
        val app = RuntimeEnvironment.getApplication()
        val downloads = checkNotNull(app.getExternalFilesDir(Environment.DIRECTORY_DOWNLOADS))
        val existing = File(downloads, entry.name).apply { writeText("existing") }
        val bytes = byteArrayOf(1, 2, 3, 4)
        val sdk = Build.VERSION.SDK_INT
        try {
            // Use the already staged API 35 SDK to exercise the API 28 storage branch.
            ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", 28)
            serveDownload(bytes, "file")
            val result = runCatching { api.saveDownload(app, entry) { _, _ -> } }
            assertTrue(result.exceptionOrNull() is DigestMismatch)
            assertEquals(listOf(entry.name), downloads.list()!!.toList())
            serveDownload(bytes)
            api.saveDownload(app, entry) { _, _ -> }
            assertArrayEquals(bytes, File(downloads, "(1) " + entry.name).readBytes())
            assertEquals("existing", existing.readText())
        } finally {
            ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", sdk)
        }
    }

    @Test fun searchPaginatesAndResolvesNestedHitByVersionInsteadOfName() = runBlocking {
        val file = """{"kind":"entry","fileId":"g","fileVersion":${version.canonical},"name":"clip.bin","expiresAt":"2030-01-01T00:00:00Z","isDirectory":false}"""
        val other = file.replace(version.canonical, fileVersion(7).canonical)
        val dir = other.replace("clip.bin", "sub").replace("false", "true")
        dispatch { fields ->
            when {
                fields.string("kind") == "search" && !fields.has("cursor") ->
                    json("""{"kind":"page","entries":[],"nextCursor":"256"}""")
                fields.string("kind") == "browse" && fields.getAsJsonObject("target") == folder.json() ->
                    json("""{"kind":"page","entries":[$other,$dir]}""")
                else -> json("""{"kind":"page","entries":[$file]}""")
            }
        }
        val first = api.search("movies", "inbox", "clip")
        val match = api.search("movies", "inbox", "clip", first.nextCursor).entries.single()
        assertEquals(folder.child("sub").child("clip.bin"), api.locate(folder, match))
        repeat(2) { index ->
            val body = take("search", "control")
            assertEquals(folder.json(), body["target"])
            assertEquals("clip", body.string("query"))
            assertEquals(if (index == 0) null else "256", body["cursor"]?.asString)
        }
        assertEquals("/v1/files/resolve", server.takeRequest().target)
        assertEquals(folder.json(), take("browse", "control")["target"])
        assertEquals(folder.child("sub").json(), take("browse", "control")["target"])
    }

    @Test fun resolveRefusesWrongShareRootAndNameAndDoesNotScanOnExplicitGrantExpiry() = runBlocking {
        for (bad in listOf(SharePath("other", "inbox/clip.bin"), SharePath("movies", "inbox2/clip.bin"),
            SharePath("movies", "inbox/fake.bin"))) {
            server.enqueue(MockResponse.Builder().body(bad.json().toString()).build())
            assertTrue(runCatching { api.locate(folder, entry) }.exceptionOrNull() is InvalidResponse)
        }
        server.enqueue(MockResponse.Builder().code(404).body("""{"kind":"file_error","code":"file_id_expired"}""").build())
        assertTrue(runCatching { api.locate(folder, entry) }.exceptionOrNull() is MediaVersionMismatchException)
        assertEquals(4, server.requestCount)
    }

    @Test fun reviewedBatchIsBoundToAllVersionsAndEachTagCanOnlyRunOnce() {
        val gate = AuthGate(Prompt { _, _, done -> done(true) }, { 1L }, requireUnlock = false)
        val items = listOf(destination to version, folder.child("b") to version)
        var token: OperationAuthToken? = null
        gate.authorize(api.trashBatchTarget(items)) { token = it }
        assertThrows(IllegalStateException::class.java) {
            api.authorizeTrashBatch(listOf(items.first(), items.last().first to fileVersion(5)), gate, token!!)
        }
        assertThrows(IllegalStateException::class.java) { api.authorizeTrashBatch(items, gate, token!!) }
        gate.authorize(api.trashBatchTarget(items)) { token = it }
        val authorized = api.authorizeTrashBatch(items, gate, token!!)
        assertThrows(IllegalStateException::class.java) { api.authorizeTrashBatch(items, gate, token!!) }
        server.enqueue(MockResponse.Builder().code(409).build())
        assertThrows(LanFailure::class.java) { authorized.first()() }
        assertThrows(IllegalStateException::class.java) { authorized.first()() }
        assertEquals(1, server.requestCount)
    }

    @Test fun rawTagCallsAndReusedOrRetargetedTokensCannotBypassTheGate() {
        val gate = AuthGate(Prompt { _, _, done -> done(true) }, { 1L })
        gate.unlock { assertTrue(it) }
        val fields = destination.json().apply { add("fileVersion", version.json()) }
        assertThrows(IllegalStateException::class.java) { business.post("trash/tag", fields) }
        var token: OperationAuthToken? = null
        gate.authorize(api.trashTarget(destination, version)) { token = it }
        assertThrows(IllegalStateException::class.java) { api.tagTrash(destination, fileVersion(5), gate, token!!) }
        assertThrows(IllegalStateException::class.java) { api.tagTrash(destination, version, gate, token!!) }
        assertEquals(0, server.requestCount)
    }
}
