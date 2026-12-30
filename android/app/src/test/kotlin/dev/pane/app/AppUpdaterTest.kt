package dev.pane.app

import android.os.Looper
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.ui.installSession
import dev.pane.app.updater.*
import kotlinx.coroutines.*
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.ByteArrayOutputStream
import java.net.InetAddress
import java.net.Proxy
import java.util.concurrent.TimeUnit

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class AppUpdaterTest {
    private val server = MockWebServer().apply { start(InetAddress.getByName("127.0.0.1"), 0) }
    private val base = "http://127.0.0.1:${server.port}"
    private val updater = AppUpdater("$base/latest".toHttpUrl(), OkHttpClient.Builder().proxy(Proxy.NO_PROXY).build())
    private val name = "pane-v1.2.0-release.apk"
    private val content = "verified".repeat(20_000)
    private val hash = content.toByteArray().sha256().hex()
    private val app = RuntimeEnvironment.getApplication()
    private val installer = app.packageManager.packageInstaller

    @After fun close() = server.close()

    private fun enqueue(body: String) = server.enqueue(MockResponse.Builder().body(body).build())
    private fun asset(file: String = name, size: Int = content.length, url: String = "$base/apk") =
        """{"name":"$file","browser_download_url":"$url","size":$size}"""

    private fun metadata(apk: String = asset(), draft: Boolean = false, prerelease: Boolean = false) {
        enqueue("""{"tag_name":"v1.2.0","draft":$draft,"prerelease":$prerelease,"assets":[$apk,
            {"name":"SHA256SUMS.txt","browser_download_url":"$base/sums"}]}""")
    }

    @Test fun stableVersionsCompareNumericallyIgnoringBuildMetadata() {
        assertTrue(newerStable("v1.10.0", "1.9.99"))
        assertTrue(newerStable("v1.2.0", "1.2.0-rc.2"))
        assertTrue(newerStable("v2.0.0+23", "1.999.999"))
        assertFalse(newerStable("v1.2.0-beta.1", "1.1.0"))
        assertFalse(newerStable("v1.2.0+31", "1.2.0+30"))
        assertFalse(newerStable("v1.2.0", "1.2.1"))
        assertThrows(IllegalArgumentException::class.java) { newerStable("v1.02.0", "1.1.0") }
        runBlocking {
            metadata(draft = true)
            metadata(prerelease = true)
            metadata()
            assertNull(updater.check("1.1.0"))
            assertNull(updater.check("1.1.0"))
            assertNull(updater.check("1.2.0"))
        }
    }

    @Test fun exactUniqueLowercaseManifestEntryIsRequired() {
        assertEquals(hash, expectedDigest("# git 42\r\n$hash  $name\r\n", name))
        assertEquals(hash, expectedDigest("$hash *$name", name))
        for (bad in listOf("", "$hash  $name.bak", "$hash  ./$name", "${hash.uppercase()}  $name",
            "$hash  $name\n$hash  $name", "${hash.drop(1)}  $name")) {
            assertThrows(InvalidUpdate::class.java) { expectedDigest(bad, name) }
        }
    }

    @Test fun invalidAssetsWrongOriginsAndCrossOriginRedirectsAreRejectedBeforeTransfer() {
        for (host in listOf("api.github.com", "github.com", "objects.githubusercontent.com",
            "release-assets.githubusercontent.com")) assertTrue(trustedOrigin("https://$host/".toHttpUrl()))
        for (invalid in listOf("http://github.com/", "https://github.com.evil.test/", "https://evil.test/",
            "https://u@github.com/", "https://github.com:8443/")) assertFalse(trustedOrigin(invalid.toHttpUrl()))
        for (invalid in listOf(asset("pane-v1.2.0-release-unsigned.apk"), asset("pane-unsigned-release.apk"),
            asset(size = (128 shl 20) + 1), asset(url = "https://evil.test/file"),
            asset("pane-a-release.apk") + "," + asset("pane-b-release.apk"))) {
            metadata(invalid)
            assertThrows(InvalidUpdate::class.java) { runBlocking { updater.check("1.0.0") } }
        }
        server.enqueue(MockResponse.Builder().code(302).addHeader("Location", "http://127.0.0.1:1/").build())
        assertThrows(InvalidUpdate::class.java) { runBlocking { updater.check("1.0.0") } }
        assertEquals(6, server.requestCount)
    }

    @Test fun releaseSelectionAndRedirectStreamProgressBeforeInstallerHandoff() = runBlocking {
        val fallback = "pane-arm64-release.apk"
        metadata(asset(fallback))
        assertEquals(fallback, updater.check("1.1.0")?.filename)
        metadata(asset(fallback) + "," + asset())
        val release = checkNotNull(updater.check("1.1.0"))
        assertEquals(name, release.filename)
        enqueue("$hash  $name")
        server.enqueue(MockResponse.Builder().code(302).addHeader("Location", "/signed").build())
        enqueue(content)
        val progress = mutableListOf<Float>()
        val output = ByteArrayOutputStream()
        updater.download(release, { progress.add(it) }) { size, write ->
            assertEquals(content.length.toLong(), size)
            write(output)
            assertEquals(1f, progress.last())
            assertArrayEquals(content.toByteArray(), output.toByteArray())
        }
        assertEquals(0f, progress.first())
        assertTrue(progress.size > 2 && progress.zipWithNext().all { (a, b) -> a < b })
    }

    @Test fun missingOrOversizeManifestNeverOpensASession() {
        metadata()
        val release = runBlocking { checkNotNull(updater.check("1.1.0")) }
        for (bad in listOf("$hash  another.apk", " ".repeat(256 * 1024 + 1))) {
            enqueue(bad)
            assertThrows(InvalidUpdate::class.java) {
                runBlocking { updater.download(release, {}) { _, _ -> fail("Session opened") } }
            }
        }
        assertEquals(3, server.requestCount)
    }

    private fun await(done: () -> Boolean) {
        repeat(500) {
            shadowOf(Looper.getMainLooper()).idle()
            if (done()) return
            Thread.sleep(10)
        }
        fail("Installer did not settle")
    }

    @Test fun mismatchAndCancellationAbandonThePackageInstallerSessionBeforeCommit() {
        metadata()
        val release = runBlocking { checkNotNull(updater.check("1.1.0")) }
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
        for (cancel in listOf(false, true)) {
            enqueue("$hash  $name")
            if (cancel) server.enqueue(MockResponse.Builder().body(content).bodyDelay(5, TimeUnit.SECONDS).build())
            else enqueue(content.reversed())
            var verified = false
            val job = scope.async {
                updater.download(release, {}) { size, write ->
                    installSession(app, size, app.packageName, checkAccess = { verified = true }, write = write)
                }
            }
            if (cancel) {
                await { server.requestCount == 5 }
                assertEquals(1, installer.mySessions.size)
                job.cancel()
            }
            await { job.isCompleted }
            if (!cancel) assertThrows(InvalidUpdate::class.java) { runBlocking { job.await() } }
            assertFalse(verified)
            assertTrue(installer.mySessions.isEmpty())
        }
        scope.cancel()
    }

    @Test fun validDownloadCommitsToTheCurrentPackageOnlyAfterVerification() {
        metadata()
        enqueue("$hash  $name")
        enqueue(content)
        val scope = CoroutineScope(Dispatchers.Main.immediate)
        var progress = 0f
        var committedAt = 0f
        val job = scope.async {
            updater.download(checkNotNull(updater.check("1.1.0")), { progress = it }) { size, write ->
                installSession(app, size, app.packageName, { committedAt = progress }, write)
            }
        }
        await { job.isCompleted }
        runBlocking { job.await() }
        assertEquals(1f, committedAt)
        val session = installer.mySessions.single()
        assertEquals(app.packageName, session.appPackageName)
        scope.cancel()
    }

    @Test fun rateLimitedApiFallsBackToWebRedirectAndSha256Manifest(): Unit = runBlocking {
        // 1. Rate-limited API + already on latest tag returns null without downloading SHA256SUMS.txt.
        server.enqueue(MockResponse.Builder().code(403).body("""{"message":"API rate limit exceeded"}""").build())
        server.enqueue(MockResponse.Builder().code(302).addHeader("Location", "/DogeOne/Pane/releases/tag/v1.3.0").build())
        assertNull(updater.check("1.3.0"))

        // 2. HTTP 429 + newer tag resolves exact release APK and size from SHA256SUMS.txt and verifies download.
        val nextName = "pane-v1.3.1-release.apk"
        server.enqueue(MockResponse.Builder().code(429).build())
        server.enqueue(MockResponse.Builder().code(302).addHeader("Location", "/DogeOne/Pane/releases/tag/v1.3.1").build())
        val manifest = "# Pane 1.3.1\r\n# $nextName ${content.length} bytes\r\n$hash  $nextName\r\n"
        enqueue(manifest)
        val release = checkNotNull(updater.check("1.3.0"))
        assertEquals("v1.3.1", release.tag)
        assertEquals(nextName, release.filename)
        assertEquals(content.length.toLong(), release.size)
        enqueue(manifest)
        enqueue(content)
        val out = ByteArrayOutputStream()
        updater.download(release, {}) { size, write ->
            assertEquals(content.length.toLong(), size)
            write(out)
        }
        assertArrayEquals(content.toByteArray(), out.toByteArray())

        // 3. Cross-origin web redirect is rejected before touching any remote host.
        server.enqueue(MockResponse.Builder().code(403).build())
        server.enqueue(MockResponse.Builder().code(302).addHeader("Location", "https://evil.test/DogeOne/Pane/releases/tag/v1.3.1").build())
        assertThrows(InvalidUpdate::class.java) { runBlocking { updater.check("1.3.0") } }
    }
}
