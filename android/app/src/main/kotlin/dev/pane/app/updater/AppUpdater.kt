package dev.pane.app.updater

import com.google.gson.JsonObject
import com.google.gson.JsonParser
import dev.pane.app.protocol.hex
import dev.pane.app.transport.withCall
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.ResponseBody
import java.io.IOException
import java.io.OutputStream
import java.security.MessageDigest
import java.util.concurrent.TimeUnit

private const val MAX_APK = 128L shl 20
private const val MAX_SUMS = 256L shl 10
private val latest = "https://api.github.com/repos/DogeOne/Pane/releases/latest".toHttpUrl()
private val origins = setOf("api.github.com", "github.com", "objects.githubusercontent.com",
    "release-assets.githubusercontent.com")

internal fun trustedOrigin(url: HttpUrl) = url.isHttps && url.port == 443 && url.host in origins &&
    url.username.isEmpty() && url.password.isEmpty()

// Only a stable tag can be offered. At equal core versions it supersedes a prerelease.
private val version = Regex("""v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?""")
internal fun newerStable(tag: String, installed: String): Boolean {
    val next = requireNotNull(version.matchEntire(tag)).groupValues
    if (next[4].isNotEmpty()) return false
    val current = requireNotNull(version.matchEntire(installed)).groupValues
    for (i in 1..3) {
        if (next[i] != current[i]) return compareValuesBy(next[i], current[i], String::length, { it }) > 0
    }
    return current[4].isNotEmpty()
}

internal class InvalidUpdate : IOException()

internal fun expectedDigest(manifest: String, filename: String): String {
    val line = Regex("""([0-9a-f]{64}) [ *]""" + Regex.escape(filename))
    return manifest.lineSequence().mapNotNull { line.matchEntire(it)?.groupValues?.get(1) }
        .singleOrNull() ?: throw InvalidUpdate()
}

private val signedApk = Regex("""pane-[a-zA-Z0-9.+_-]+-release\.apk""")
private fun String.isReleaseApk() = matches(signedApk) && !contains("-unsigned", true)

internal data class Release(val tag: String, val filename: String, val apk: HttpUrl, val sums: HttpUrl, val size: Long)

/** Separate public HTTPS client. Leave the platform trust store, proxy selector and VPN routing intact. */
internal class AppUpdater(
    private val endpoint: HttpUrl = latest,
    client: OkHttpClient = OkHttpClient()
) {
    private val http = client.newBuilder().followRedirects(false).followSslRedirects(false).build()

    private fun checked(url: HttpUrl): HttpUrl {
        val permitted = if (endpoint.host == "127.0.0.1") {
            url.host == endpoint.host && url.scheme == endpoint.scheme && url.port == endpoint.port
        } else trustedOrigin(url)
        if (!permitted) throw InvalidUpdate()
        return url
    }

    private suspend fun <T> get(url: HttpUrl, limit: Long, consume: (ResponseBody) -> T): T = withCall { token ->
        var next = checked(url)
        repeat(6) { hop ->
            val call = http.newCall(Request.Builder().url(next).header("User-Agent", "Pane-Android").build())
            call.timeout().timeout(if (limit == MAX_APK) 600L else 20L, TimeUnit.SECONDS)
            token.attach(call, replace = hop != 0)
            call.execute().use { response ->
                if (response.isRedirect) {
                    next = checked(response.header("Location")?.let(next::resolve) ?: throw InvalidUpdate())
                } else {
                    if (response.code != 200) throw IOException("HTTP " + response.code)
                    if (response.body.contentLength() > limit) throw InvalidUpdate()
                    return@withCall consume(response.body)
                }
            }
        }
        throw InvalidUpdate()
    }

    private suspend fun text(url: HttpUrl, limit: Long) = get(url, limit) {
        val source = it.source()
        if (source.request(limit + 1)) throw InvalidUpdate()
        source.readUtf8()
    }

    suspend fun check(installed: String): Release? {
        val info = JsonParser.parseString(text(endpoint, 1L shl 20)).asJsonObject
        if (info["draft"].asBoolean || info["prerelease"].asBoolean) return null
        val tag = info["tag_name"].asString
        if (!newerStable(tag, installed)) return null
        val assets = info.getAsJsonArray("assets").map { it.asJsonObject }
        val sums = assets.singleOrNull { it["name"].asString == "SHA256SUMS.txt" } ?: throw InvalidUpdate()
        val exact = "pane-v" + tag.removePrefix("v") + "-release.apk"
        val apks = assets.filter { it["name"].asString.isReleaseApk() }
        val apk = apks.singleOrNull { it["name"].asString == exact } ?: apks.singleOrNull() ?: throw InvalidUpdate()
        val size = apk["size"].asLong
        if (size !in 1..MAX_APK) throw InvalidUpdate()
        fun JsonObject.url() = checked(get("browser_download_url").asString.toHttpUrl())
        return Release("v" + tag.removePrefix("v"), apk["name"].asString, apk.url(), sums.url(), size)
    }

    // The installer abandons on any exception. Only a completely verified writer may return to commit.
    suspend fun download(
        release: Release, progress: (Float) -> Unit,
        install: suspend (Long, suspend (OutputStream) -> Unit) -> Unit
    ) {
        if (release.size !in 1..MAX_APK || !release.filename.isReleaseApk()) throw InvalidUpdate()
        val expected = expectedDigest(text(release.sums, MAX_SUMS), release.filename)
        install(release.size) { output ->
            val context = currentCoroutineContext()
            val digest = MessageDigest.getInstance("SHA-256")
            var written = 0L
            progress(0f)
            get(release.apk, MAX_APK) { body ->
                val input = body.byteStream()
                val buffer = ByteArray(64 * 1024)
                while (true) {
                    context.ensureActive()
                    val count = input.read(buffer)
                    if (count < 0) break
                    written += count
                    if (written > release.size) throw InvalidUpdate()
                    digest.update(buffer, 0, count)
                    output.write(buffer, 0, count)
                    if (written < release.size) progress((written.toFloat() / release.size).coerceAtMost(Math.nextDown(1f)))
                }
            }
            if (written != release.size || digest.digest().hex() != expected) throw InvalidUpdate()
            progress(1f)
            context.ensureActive()
        }
    }
}
