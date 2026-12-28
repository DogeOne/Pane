package dev.pane.app

import android.hardware.biometrics.BiometricManager
import android.os.Looper
import android.view.WindowManager
import android.view.inspector.WindowInspector
import androidx.biometric.BiometricManager as AndroidXBiometrics
import androidx.biometric.BiometricPrompt
import androidx.compose.runtime.snapshots.Snapshot
import androidx.compose.ui.node.RootForTest
import androidx.compose.ui.semantics.SemanticsActions
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.semantics.getAllSemanticsNodes
import androidx.compose.ui.semantics.getOrNull
import androidx.core.view.allViews
import androidx.lifecycle.ViewModelProvider
import androidx.room.Room
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.Prompt
import dev.pane.app.auth.PromptSlot
import dev.pane.app.data.*
import org.junit.After
import org.junit.Assert.*
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.shadow.api.Shadow
import org.robolectric.shadows.ShadowBiometricManager
import org.robolectric.shadows.ShadowChoreographer
import org.robolectric.shadows.ShadowSystemClock
import org.robolectric.util.ReflectionHelpers
import java.time.Duration

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class LaunchTest {
    private val context get() = RuntimeEnvironment.getApplication()
    private lateinit var db: PaneDatabase
    private val MainActivity.secure get() = window.attributes.flags and WindowManager.LayoutParams.FLAG_SECURE != 0
    private val MainActivity.pendingPrompt get() = ViewModelProvider(this)[PromptSlot::class.java].pending

    @Before fun prepare() {
        // The lock screen spinner would otherwise keep scheduling frames while idle() drains.
        ShadowChoreographer.setPaused(true)
        // Supply the real repository with a test protector in place of the hardware Keystore.
        db = Room.inMemoryDatabaseBuilder(context, PaneDatabase::class.java).allowMainThreadQueries().build()
        ReflectionHelpers.setStaticField(PaneRepository::class.java, "instance", PaneRepository(db, testProtector()))
        Shadow.extract<ShadowBiometricManager>(context.getSystemService(BiometricManager::class.java)).apply {
            setCanAuthenticate(true)
            setAuthenticatorType(BiometricManager.Authenticators.BIOMETRIC_STRONG)
        }
    }

    @After fun close() {
        ShadowChoreographer.setPaused(false)
        ReflectionHelpers.setStaticField(PaneRepository::class.java, "instance", null)
        db.close()
    }

    private fun configure(settings: SecuritySettings) {
        val gate = AuthGate(Prompt { _, _, _ -> fail() }, { 0L }, requireUnlock = false)
        SecurityPreferences(context).update(settings, gate) { assertTrue(it) }
    }

    private fun MainActivity.confirmPrompt() {
        val main = shadowOf(Looper.getMainLooper())
        repeat(500) {
            main.idle()
            if (pendingPrompt != null) {
                supportFragmentManager.executePendingTransactions()
                val fragment = supportFragmentManager.fragments.single { it.javaClass.simpleName == "BiometricFragment" }
                val type = BiometricPrompt.AuthenticationResult::class.java
                val success = type.declaredConstructors.single().apply { isAccessible = true }
                    .newInstance(null, BiometricPrompt.AUTHENTICATION_RESULT_TYPE_BIOMETRIC)
                fragment.javaClass.getDeclaredMethod("onAuthenticationSucceeded", type)
                    .apply { isAccessible = true }.invoke(fragment, success)
                // Advance through the Compose traversal barrier so AndroidX can deliver the queued callback.
                main.idleFor(Duration.ofMillis(100))
                assertNull(pendingPrompt)
                return
            }
            Thread.sleep(10)
        }
        fail("No biometric prompt appeared")
    }

    @OptIn(androidx.compose.ui.ExperimentalComposeUiApi::class)
    @Test fun defaultLaunchGoesStraightHomeAndStaysOpenAcrossBackground() {
        Robolectric.buildActivity(MainActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            assertFalse(activity.isFinishing)
            assertFalse(activity.secure)
            assertTrue(activity.unlocked)
            assertNull(activity.pendingPrompt)
            shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(150))
            val root = activity.window.decorView.allViews.filterIsInstance<RootForTest>().single()
            val labels = root.semanticsOwner.getAllSemanticsNodes(mergingEnabled = false)
                .flatMap { it.config.getOrNull(SemanticsProperties.Text).orEmpty() }.map { it.text }
            assertTrue(activity.getString(R.string.your_computers) in labels)
            assertTrue(activity.getString(R.string.pair_computer) in labels)
            assertFalse(activity.getString(R.string.lock_prompt) in labels)
            controller.pause().stop()
            assertTrue(activity.unlocked)
            ShadowSystemClock.advanceBy(Duration.ofHours(1))
            controller.restart().start().resume()
            assertTrue(activity.unlocked)
            assertNull(activity.pendingPrompt)
        }
    }

    @OptIn(androidx.compose.ui.ExperimentalComposeUiApi::class)
    // Keep the sheet's manually advanced frame clock in its own Robolectric sandbox.
    @Config(instrumentedPackages = ["dev.pane.app.ui", "dev.pane.app.auth"])
    @Test fun screenshotPolicyAppliesOnLaunchAndImmediatelyAfterConfirmedChanges() {
        configure(SecuritySettings(blockScreenshots = true))
        Robolectric.buildActivity(MainActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            fun tap(id: Int) {
                val label = activity.getString(id)
                Snapshot.sendApplyNotifications()
                repeat(20) { shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(32)) }
                val nodes = WindowInspector.getGlobalWindowViews().asSequence().flatMap { it.allViews }
                    .filterIsInstance<RootForTest>()
                    .flatMap { it.semanticsOwner.getAllSemanticsNodes(mergingEnabled = true) }
                val button = nodes.single { node ->
                    val config = node.config
                    label in config.getOrNull(SemanticsProperties.ContentDescription).orEmpty() ||
                        config.getOrNull(SemanticsProperties.Text)?.any { it.text == label } == true
                }
                assertTrue(button.config[SemanticsActions.OnClick].action!!.invoke())
            }
            assertTrue(activity.secure)
            tap(R.string.settings)
            tap(R.string.block_screenshots)
            assertTrue(activity.secure)
            activity.confirmPrompt()
            assertFalse(activity.secure)
            assertFalse(SecurityPreferences(context).read().blockScreenshots)
            tap(R.string.block_screenshots)
            assertTrue(activity.secure)
            assertNull(activity.pendingPrompt)
        }
    }

    @Test fun noBiometricHardwareCannotEnableIrreversibleProtections() =
        assertProtectionUnavailable(AndroidXBiometrics.BIOMETRIC_ERROR_NO_HARDWARE)

    @Test fun noEnrolledBiometricCannotEnableIrreversibleProtections() =
        assertProtectionUnavailable(AndroidXBiometrics.BIOMETRIC_ERROR_NONE_ENROLLED)

    private fun assertProtectionUnavailable(status: Int) {
        Shadow.extract<ShadowBiometricManager>(context.getSystemService(BiometricManager::class.java)).apply {
            setCanAuthenticate(false)
            setAuthenticatorType(status)
        }
        assertEquals(status, AndroidXBiometrics.from(context)
            .canAuthenticate(AndroidXBiometrics.Authenticators.BIOMETRIC_STRONG))
        fun assertOpen(activity: MainActivity) {
            assertEquals(SecuritySettings(), SecurityPreferences(context).read())
            assertEquals(SecuritySettings(), activity.security)
            assertFalse(activity.secure)
            assertTrue(activity.unlocked)
            assertNull(activity.pendingPrompt)
        }
        Robolectric.buildActivity(MainActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            val modes = AppLockMode.entries.filterNot { it == AppLockMode.OFF }.map { SecuritySettings(it) }
            for (next in modes + SecuritySettings(blockScreenshots = true)) {
                var applied: Boolean? = null
                activity.changeSecurity(next) { applied = it }
                assertEquals(false, applied)
                assertEquals(R.string.strong_biometric_required, activity.securityFailureMessage)
                assertOpen(activity)
            }
            controller.pause().stop().restart().start().resume()
            assertOpen(activity)
        }
        Robolectric.buildActivity(MainActivity::class.java).use { assertOpen(it.setup().get()) }
    }

    @Test fun alwaysPromptsOnColdLaunchAndEveryReturn() {
        configure(SecuritySettings(AppLockMode.ALWAYS))
        Robolectric.buildActivity(MainActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            assertFalse(activity.unlocked)
            activity.confirmPrompt()
            assertTrue(activity.unlocked)
            controller.pause().stop()
            assertFalse(activity.unlocked)
            controller.restart().start().resume()
            assertFalse(activity.unlocked)
            activity.confirmPrompt()
            assertTrue(activity.unlocked)
        }
    }

    @Test fun timedLockPromptsOnLaunchAndOnlyAfterTheFullTimeout() {
        configure(SecuritySettings(AppLockMode.AFTER_5_MIN))
        Robolectric.buildActivity(MainActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            assertFalse(activity.unlocked)
            activity.confirmPrompt()
            assertTrue(activity.unlocked)
            controller.pause().stop()
            ShadowSystemClock.advanceBy(Duration.ofMinutes(4))
            controller.restart().start().resume()
            assertTrue(activity.unlocked)
            assertNull(activity.pendingPrompt)
            controller.pause().stop()
            ShadowSystemClock.advanceBy(Duration.ofMinutes(5))
            controller.restart().start().resume()
            assertFalse(activity.unlocked)
            activity.confirmPrompt()
            assertTrue(activity.unlocked)
        }
    }

    @Test fun changingLockModeAffectsTheCurrentSessionWithoutRestart() {
        Robolectric.buildActivity(MainActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            activity.changeSecurity(SecuritySettings(AppLockMode.ALWAYS)) { assertTrue(it) }
            assertTrue(activity.unlocked)
            assertNull(activity.pendingPrompt)
            controller.pause().stop().restart().start().resume()
            assertFalse(activity.unlocked)
            activity.confirmPrompt()
            activity.changeSecurity(SecuritySettings()) { assertTrue(it) }
            assertEquals(AppLockMode.ALWAYS, activity.security.appLockMode)
            activity.confirmPrompt()
            controller.pause().stop().restart().start().resume()
            assertTrue(activity.unlocked)
            assertNull(activity.pendingPrompt)
        }
    }
}
