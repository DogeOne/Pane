package dev.pane.app

import dev.pane.app.api.*
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.ui.*
import com.google.zxing.BarcodeFormat
import com.google.zxing.qrcode.QRCodeWriter
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.time.Instant

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], manifest = Config.NONE)
@ConscryptMode(ConscryptMode.Mode.OFF)
class LanMvpFlowTest {
    private val share = Share("movies", true, true, true)
    private val entry = Entry("opaque", fileVersion(), "movie.mp4", false, Instant.now().plusSeconds(120))
    private val connected = LanState(Screen.SHARES, Connection.VERIFIED, shares = listOf(share), lastSyncUtc = 123)

    @Test fun offlineScannerReadsARealQrLumaPlaneAndIgnoresBlankFrames() {
        val invite = invite(DeviceIdentity.generate())
        val text = "pane://pair?invite=" + Wire.canonical(invite).base64Url()
        val image = QRCodeWriter().encode(text, BarcodeFormat.QR_CODE, 600, 600)
        val buffer = ByteArray(image.width * image.height) {
            if (image[it % image.width, it / image.width]) 0 else (-1).toByte()
        }
        assertEquals(invite, parseInvite(checkNotNull(decodeQr(buffer, image.width, image.height))))
        assertNull(decodeQr(ByteArray(buffer.size), image.width, image.height))
    }

    @Test fun qrAndManualInviteLeadToSixDigitSasThenExplicitConfirmation() {
        val invite = invite(DeviceIdentity.generate())
        val bytes = Wire.canonical(invite)
        assertEquals(invite, parseInvite(bytes.decodeToString()))
        assertEquals(invite, parseInvite("pane://pair?invite=" + bytes.base64Url()))
        val pairing = LanState(screen = Screen.PAIR)
        assertThrows(IllegalStateException::class.java) { pairing.paired() }
        assertThrows(IllegalArgumentException::class.java) { pairing.challenge("123") }
        val pending = pairing.challenge("012345")
        assertTrue(pending.busy)
        assertEquals("012345", pending.sas)
        assertNull(pending.paired().sas)
        assertEquals(Screen.COMPUTERS, pending.paired().screen)
    }

    @Test fun malformedExpiredAndDuplicateInviteFieldsAreRejected() {
        val invite = invite(DeviceIdentity.generate())
        val text = Wire.canonical(invite).decodeToString()
        val payload = text.toByteArray().base64Url()
        for (value in listOf("pane://pair?invite=$payload=", "pane://pair?invite=$payload&extra=1",
            "https://example.invalid/pair?invite=$payload", text.replace("true", "false"),
            text.replace("{", """{"kind":"invite","""), text.replace("inviteToken", "token"))) {
            assertThrows(IllegalArgumentException::class.java) { parseInvite(value) }
        }
        assertThrows(ExpiredInvite::class.java) { parseInvite(text, Instant.now().plusSeconds(400)) }
    }

    @Test fun pinChangeAndRevocationClearSasAndAllReadCapabilities() {
        val pending = LanState(Screen.PAIR).challenge("543210")
        val failed = pending.disconnected(Connection.UNVERIFIED, "Host key changed.")
        assertNull(failed.sas)
        assertFalse(failed.busy)
        val folder = connected.page(share, "folder", Page(listOf(entry), "cursor"), null)
        val revoked = folder.disconnected(Connection.REVOKED, null)
        assertEquals(Screen.COMPUTERS, revoked.screen)
        assertTrue(revoked.entries.isEmpty() && revoked.shares.isEmpty())
        assertNull(revoked.nextCursor)
        assertNull(revoked.share)
        assertThrows(IllegalArgumentException::class.java) { revoked.page(share, "", Page(emptyList(), null), null) }
    }

    @Test fun cursorBoundToItsFolderRefreshReplacesAndDenialIsNotAnEmptyPage() {
        val first = connected.page(share, "", Page(listOf(entry), "next"), null)
        val second = first.page(share, "", Page(listOf(entry.copy(name = "more")), null), "next")
        assertEquals(listOf("movie.mp4", "more"), second.entries.map { it.name })
        assertNull(second.nextCursor)
        assertThrows(IllegalArgumentException::class.java) { first.page(share, "other", Page(emptyList(), null), "next") }
        assertTrue(second.page(share, "", Page(emptyList(), null), null).empty)
        assertTrue(connected.copy(shares = emptyList()).empty)
        assertFalse(first.denied().empty)
        assertNull(first.denied().nextCursor)
        assertTrue(first.denied().entries.isEmpty())
    }

    @Test fun everyUnsafePathStopsPlaybackInAppAndRetainsOnlySyncTime() {
        val app = shadowOf(RuntimeEnvironment.getApplication())
        val playing = connected.page(share, "folder", Page(listOf(entry), "cursor"), null).copy(screen = Screen.PLAYER)
        for (path in DirectPathState.entries.filterNot { it == DirectPathState.VERIFIED_LAN }) {
            val paused = playing.disconnected(Connection.from(path), path.diagnostic)
            assertFalse(paused.available)
            assertEquals(Screen.SHARES, paused.screen)
            assertTrue(paused.entries.isEmpty())
            assertEquals(123L, paused.lastSyncUtc)
            assertFalse(paused.toString().contains(entry.fileId))
            assertNull(app.nextStartedActivity)
        }
    }
}
