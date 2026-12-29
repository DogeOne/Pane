@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app

import android.os.Looper
import android.content.Intent
import androidx.media3.common.Player
import androidx.media3.common.SimpleBasePlayer
import dev.pane.app.api.*
import dev.pane.app.data.PlaybackProgressEntity
import dev.pane.app.player.*
import dev.pane.app.protocol.Wire
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.Robolectric
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.IOException
import kotlinx.coroutines.*
import org.robolectric.RuntimeEnvironment
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.time.Instant

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], manifest = Config.NONE)
@ConscryptMode(ConscryptMode.Mode.OFF)
class UnifiedTimelineTest {
    private val duration = 360_000L
    private val clock = PlaybackTimelineCoordinator(duration)
    private val window = Timeline(duration, 50_000, 50_000, 75_000, 50_000)
    private val init = Fragment("session", window, 0, false, byteArrayOf(1))

    private fun install() {
        assertTrue(clock.install(clock.restart(window.start, Quality.HD), init))
    }

    @Test fun statGrantRenewsBeforePcExpiryEvenWithPairingClockSkew() {
        val pc = Instant.parse("2026-12-01T00:00:25Z")
        val statMs = 123_456L
        val grant = GrantRenewal(statMs, pc.plusSeconds(120))
        for (skew in listOf(-30L, -25L, 0L, 25L, 30L)) {
            val first = (0L..120L step 5).first { seconds ->
                grant.due(statMs + seconds * 1000, pc.plusSeconds(seconds + skew))
            }
            assertEquals(minOf(90L, 105L - skew), first)
            assertTrue(pc.plusSeconds(first) < pc.plusSeconds(120))
        }
        assertFalse(grant.due(statMs + 89_999, pc.minusSeconds(25)))
        assertTrue(grant.due(statMs + 90_000, pc.minusSeconds(25)))
    }

    @Test fun mediaServiceAndLocalControlsShareTheSamePlayer() {
        val service = Robolectric.buildService(PanePlaybackService::class.java).create()
        try {
            val playback = service.get()
            val binder = playback.onBind(Intent(PanePlaybackService.LOCAL)) as PanePlaybackService.LocalBinder
            val session = playback.sessions.single()
            assertSame(binder.playback.player, session.player)
            install()
            binder.playback.player.clock = clock
            assertEquals(duration, session.player.duration)
            assertEquals(window.start, session.player.currentPosition)
            assertTrue(session.player.isCurrentMediaItemSeekable)
            binder.playback.player.clock = null
        } finally { service.destroy() }
    }

    private class LocalPlayer : SimpleBasePlayer(Looper.getMainLooper()) {
        override fun getState(): State = State.Builder()
            .setAvailableCommands(Player.Commands.Builder().addAllCommands().build())
            .setPlaylist(listOf(MediaItemData.Builder("local").setDurationUs(25_000_000).build()))
            .setCurrentMediaItemIndex(0).setContentPositionMs(4321)
            .setContentBufferedPositionMs { 7000L }.setPlaybackState(Player.STATE_READY).build()
    }

    @Test fun forwardingPlayerActuallyExposesOriginalDurationPositionAndAbsoluteSeeks() {
        install()
        val seeks = mutableListOf<Long>()
        var stopped = false
        val player = UnifiedTimelinePlayer(LocalPlayer(), { seeks.add(it) }, { stopped = true })
        player.clock = clock
        assertTrue(player.isCurrentMediaItemSeekable)
        assertEquals(duration, player.duration)
        assertEquals(54_321L, player.currentPosition)
        assertEquals(57_000L, player.bufferedPosition)
        assertFalse(player.isCommandAvailable(Player.COMMAND_CHANGE_MEDIA_ITEMS))
        player.seekTo(210_000L)
        player.seekBack()
        player.seekForward()
        assertEquals(listOf(210_000L, 54_321L - player.seekBackIncrement, 54_321L + player.seekForwardIncrement), seeks)
        player.stop()
        assertTrue(stopped)
    }

    @Test fun directSeeksReuseEntireOriginal() {
        for (at in listOf(0, 99, duration)) {
            assertNull(clock.seek(at))
            assertEquals(at, clock.originalPosition(at))
        }
        assertEquals(duration, clock.originalPosition(Long.MAX_VALUE))
    }

    @Test fun knownWindowReusesSessionAndExclusiveBoundaryRebuilds() {
        install()
        assertNull(clock.seek(50_000))
        assertNull(clock.seek(74_999))
        assertEquals("session", clock.sessionId)
        val outside = checkNotNull(clock.seek(75_000))
        assertEquals("session", outside.previousSession)
        assertEquals(75_000, outside.target)
        assertNull(clock.sessionId)
        assertEquals(75_000, clock.originalPosition(42))
    }

    @Test fun rapidSeeksDiscardObsoleteInstallAndWindowNotifications() {
        install()
        val obsolete = checkNotNull(clock.seek(10))
        val latest = checkNotNull(clock.seek(250_000))
        assertFalse(clock.install(obsolete, init))
        val next = Timeline(duration, latest.target, latest.target, latest.target, latest.target)
        assertTrue(clock.install(latest, init.copy(sessionId = "new", timeline = next)))
        clock.update("session", window)
        assertEquals(next, clock.window)
        assertEquals(250_100, clock.originalPosition(100))
    }

    @Test fun qualitySwitchTearsDownAndPreservesExactOriginalPosition() {
        install()
        val at = clock.originalPosition(4321)
        val plan = clock.restart(at, Quality.SD)
        assertEquals(54_321, plan.target)
        assertEquals("session", plan.previousSession)
        val newWindow = Timeline(duration, at, at, at + 6000, at)
        assertTrue(clock.install(plan, init.copy(sessionId = "sd", timeline = newWindow)))
        assertEquals(at, clock.originalPosition(0))
        val original = clock.restart(clock.originalPosition(237), Quality.ORIGINAL)
        assertEquals("sd", original.previousSession)
        assertTrue(clock.install(original, null))
        assertEquals(54_558, clock.originalPosition(original.target))
        assertEquals(0, clock.baseMs)
    }

    @Test fun fmp4EvictionDoesNotMoveDecodeBaseButHlsSlideDoes() {
        install()
        val slide = window.copy(start = 60_000, segmentStart = 60_000)
        clock.update("session", slide)
        assertEquals(50_000, clock.baseMs)
        assertFalse(clock.contains(51_000))
        val plan = clock.restart(window.start, Quality.FULL_HD, hls = true)
        assertTrue(clock.install(plan, Playlist("next", window, listOf(ReadySegment("s0", window.start, 1000)))))
        clock.update("next", slide)
        assertEquals(60_000, clock.originalPosition(0))
        assertNull(clock.seek(64_000))
        assertTrue(checkNotNull(clock.seek(30_000)).hls)
    }

    @Test fun readyOnlyHlsManifestAdvancesSequenceWithoutPrefilling() {
        val manifest = ReadyManifest()
        val items = listOf(ReadySegment("aa", 50_000, 1020), ReadySegment("bb", 51_000, 1000))
        val playlist = Playlist("h", window.copy(end = 52_000), items)
        val text = manifest.encode(playlist)
        assertEquals(listOf("aa.ts", "bb.ts"), text.lines().filter { it.endsWith(".ts") })
        assertFalse("#EXT-X-ENDLIST" in text)
        assertTrue("#EXTINF:1.0," in text)
        val slide = manifest.encode(playlist.copy(segments = items.drop(1)))
        assertTrue("#EXT-X-MEDIA-SEQUENCE:1" in slide)
        assertFalse("aa.ts" in slide)
        assertTrue("#EXT-X-ENDLIST" in manifest.encode(playlist.copy(timeline = window.copy(duration = 52_000, end = 52_000))))
    }

    @Test fun rejectsUnreadyFutureAndDuplicateHlsSegments() {
        fun parse(parts: String) = PaneLanApi.playlist(Wire.parse(
            """{"kind":"hls_playlist","sessionId":"s","timeline":{"originalDurationMs":5000,"originalPositionMs":0,"windowStartPtsMs":0,"windowEndPtsMs":1000,"segmentStartPtsMs":0},"segments":[$parts]}""".toByteArray()).asJsonObject)
        val part = """{"segmentId":"s0","startPtsMs":0,"durationMs":1000,"ready":true}"""
        assertEquals(1, parse(part).segments.size)
        listOf("", part.replace("true", "false"), part.replace("1000", "1001"), "$part,$part").forEach {
            assertThrows(IllegalArgumentException::class.java) { parse(it) }
        }
    }

    @Test fun timedGrantsSkipSeekDelayAndNeverRestartEndedMedia() {
        val now = Instant.now()
        val grant = GrantRenewal(0, now.plusSeconds(100))
        assertFalse(renewalDue(grant, 89_999, now, false, 10, duration))
        assertTrue(renewalDue(grant, 90_000, now, false, 10, duration))
        assertTrue(renewalDue(grant, 0, now.plusSeconds(85), false, 10, duration))
        assertFalse(renewalDue(grant, 90_000, now, true, 10, duration))
        assertFalse(renewalDue(grant, 90_000, now, false, duration, duration))
        assertEquals(0L, startDelayMs(true))
        assertEquals(100L, startDelayMs(false))
    }

    @Test fun liveAndPendingSkipsAccumulateForVideoAndAudioAndKeepPrivateTitle() {
        for (time in listOf(clock, PlaybackTimelineCoordinator.streamingAudio().apply { nativeDuration(duration) })) {
            time.restart(30_000L, Quality.ORIGINAL)
            val player = UnifiedTimelinePlayer(LocalPlayer(), { time.seek(it) }, {})
            player.clock = time
            assertEquals(10_000L, player.seekForwardIncrement)
            assertEquals(10_000L, player.seekBackIncrement)
            player.skip(true)
            player.skip(true)
            assertEquals(50_000L, time.pending?.target)
            player.skip(false)
            assertEquals(40_000L, time.pending?.target)
            assertEquals("Pane", player.currentMediaItem!!.mediaMetadata.title)
        }
    }

    @Test fun slowPutDoesNotBlockRoomAndOnlyNewestSampleWaits() = runBlocking {
        val movie = Movie("host", "share", "film", fileVersion(), duration)
        val blocked = CountDownLatch(1)
        val started = CountDownLatch(1)
        val saved = CountDownLatch(1)
        val puts = java.util.concurrent.CopyOnWriteArrayList<Long>()
        val failures = java.util.concurrent.CopyOnWriteArrayList<Exception>()
        val store = ResumeProgress(movie, { null }, { null }, { if (it.positionMs == 200L) saved.countDown() }, { at, _ ->
            puts.add(at)
            started.countDown()
            blocked.await(5, TimeUnit.SECONDS)
        })
        val job = SupervisorJob()
        val writer = ProgressWriter(CoroutineScope(Dispatchers.IO + job))
        try {
            writer.submit(store, 1L) { failures.add(it) }
            assertTrue(started.await(5, TimeUnit.SECONDS))
            for (at in 2L..200L) writer.submit(store, at) { failures.add(it) }
            assertTrue(saved.await(5, TimeUnit.SECONDS))
            assertEquals(listOf(1L), puts)
        } finally {
            blocked.countDown()
            job.complete()
            job.join()
        }
        assertTrue(failures.isEmpty())
        assertEquals(listOf(1L, 200L), puts)
    }

    @Test fun missingPreviouslyObservedPcProgressResetsOfflineFallback() {
        val movie = Movie("host", "share", "film", fileVersion(), duration)
        var local: PlaybackProgressEntity? = null
        var remote: SavedProgress? = SavedProgress(movie.version, 30_000, duration, Instant.EPOCH)
        var offline = false
        val resume = ResumeProgress(movie, { if (offline) throw IOException() else remote }, { local },
            { local = it }, { _, _ -> throw IOException() })
        assertEquals(30_000, resume.load())
        assertThrows(IOException::class.java) { resume.save(90_000) }
        remote = null
        assertEquals(0, resume.load())
        offline = true
        assertEquals(0, resume.load())
    }

    @Test fun disconnectedCheckpointSurvivesReopenUntilPcRecordChangesOrCompletes() {
        val movie = Movie("host", "share", "film", fileVersion(), duration)
        val prefs = RuntimeEnvironment.getApplication().getSharedPreferences("ack", 0)
        var local: PlaybackProgressEntity? = null
        var remote = SavedProgress(movie.version, 10_000, duration, Instant.EPOCH)
        var fail = true
        fun open() = ResumeProgress(movie, { remote }, { local }, { local = it },
            { _, _ -> if (fail) throw IOException() }, prefs)
        assertEquals(10_000, open().load())
        assertThrows(IOException::class.java) { open().save(31_000) }
        assertEquals(31_000, open().load())
        remote = remote.copy(updatedAt = Instant.EPOCH.plusSeconds(1))
        assertEquals(10_000, open().load())
        fail = false
        open().save(20_000)
        remote = remote.copy(positionMs = 20_000, updatedAt = Instant.EPOCH.plusSeconds(2))
        open().confirm(20_000, dev.pane.app.transport.MediaCall())
        fail = true
        assertThrows(IOException::class.java) { open().save(42_000) }
        assertEquals(42_000, open().load())
        remote = remote.copy(updatedAt = Instant.EPOCH.plusSeconds(3))
        assertEquals(20_000, open().load())
        assertThrows(IOException::class.java) { open().save(duration) }
        assertEquals(0, open().load())
        remote = remote.copy(positionMs = 0, updatedAt = Instant.EPOCH.plusSeconds(3))
        assertEquals(0, open().load())
        remote = remote.copy(version = fileVersion(333), positionMs = 100)
        assertEquals(0, open().load())
    }

    @Test fun resumePrefersPcFallsBackToRoomAndSavesBoth() {
        val movie = Movie("host", "share", "film", fileVersion(), duration)
        var local: PlaybackProgressEntity? = null
        var saved = 0L
        var pc: () -> SavedProgress? = { null }
        val store = ResumeProgress(movie, { pc() }, { local }, { local = it }, { at, _ -> saved = at })
        assertEquals(0, store.load())
        store.save(91_234)
        assertEquals(91_234, saved)
        assertEquals(movie.version.canonical, local!!.fileVersionJson)
        assertEquals(saved, store.load())
        pc = { throw IOException() }
        assertEquals(saved, store.load())
        pc = { SavedProgress(movie.version, 123, duration, Instant.now()) }
        assertEquals(123, store.load())
        pc = { SavedProgress(fileVersion(456), 123, duration, Instant.now()) }
        assertEquals(0, store.load())
        pc = { throw MediaVersionMismatchException() }
        assertEquals(0, store.load())
        pc = { null }
        local = local!!.copy(fileVersionJson = fileVersion(457).canonical)
        assertEquals(0, store.load())
        store.save(duration)
        assertEquals(0, store.load())
    }
}
