package dev.pane.app.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.pm.ActivityInfo
import android.content.res.Configuration
import android.view.SurfaceHolder
import android.view.SurfaceView
import android.widget.Toast
import androidx.compose.foundation.*
import androidx.compose.foundation.gestures.detectDragGestures
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.layout
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.TextFieldValue
import kotlinx.coroutines.delay
import androidx.compose.ui.unit.Constraints
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.api.RemoteControlSession
import dev.pane.app.api.RemoteQuality
import dev.pane.app.auth.AuthGate
import dev.pane.app.remote.*
import java.io.Closeable
import kotlin.math.roundToInt

private val panel = Color(0xe620292c)
private val accent = Color(0xff83eed6)

@Composable internal fun RemoteControlScreen(activity: MainActivity, vm: LanViewModel, gate: AuthGate) {
    DisposableEffect(activity) {
        val orientation = activity.requestedOrientation
        val bars = WindowCompat.getInsetsController(activity.window, activity.window.decorView)
        val behavior = bars.systemBarsBehavior
        bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
        bars.hide(WindowInsetsCompat.Type.systemBars())
        var restored = false
        fun restore() {
            if (restored) return
            restored = true
            bars.show(WindowInsetsCompat.Type.systemBars())
            bars.systemBarsBehavior = behavior
            activity.requestedOrientation = orientation
        }
        // When backgrounded, Compose can pause before it disposes the viewer.
        val observer = LifecycleEventObserver { _, event -> if (event == Lifecycle.Event.ON_STOP) restore() }
        activity.lifecycle.addObserver(observer)
        onDispose {
            activity.lifecycle.removeObserver(observer)
            restore()
        }
    }
    var trackpad by remember { mutableStateOf(false) }
    var collapsed by remember { mutableStateOf(false) }
    var keyboard by remember { mutableStateOf(false) }
    var shortcuts by remember { mutableStateOf(true) }
    val session = vm.state.remoteSession
    val message = vm.state.message
    LaunchedEffect(message) {
        if (message != null) {
            Toast.makeText(activity, message.resolve(activity), Toast.LENGTH_SHORT).show()
            vm.note(null)
        }
    }
    MaterialTheme(colorScheme = darkColorScheme(primary = accent)) {
        Box(Modifier.fillMaxSize().background(Color.Black), contentAlignment = Alignment.Center) {
            if (session == null) {
                CircularProgressIndicator()
                TextButton(vm::back, Modifier.align(Alignment.TopStart).safeDrawingPadding()) {
                    Text(stringResource(R.string.remote_exit))
                }
                return@Box
            }
            // A permission downgrade must not recreate the surface and close the PC's live stream.
            key(session.sessionId) {
                val draft = remember(session.allowInput) { RemoteDraft() }
                var stats by remember { mutableStateOf(false) }
                DesktopSurface(vm, session, trackpad)
                Box(Modifier.fillMaxSize().displayCutoutPadding().imePadding().padding(6.dp)) {
                    if (stats) StreamStats(vm, session, Modifier.align(Alignment.CenterStart))
                    if (collapsed) {
                        FloatingPill { collapsed = false }
                    } else {
                        RemoteToolbar(activity, vm, gate, session, trackpad, keyboard, shortcuts,
                            Modifier.align(Alignment.TopCenter), toggleMode = { trackpad = !trackpad },
                            toggleKeyboard = { keyboard = !keyboard; draft.finishComposition() },
                            toggleShortcuts = { shortcuts = !shortcuts },
                            stats = stats, toggleStats = { stats = !stats },
                            collapse = { collapsed = true; keyboard = false; draft.finishComposition() })
                        if (session.allowInput) {
                            RemoteKeys(draft, keyboard, shortcuts, Modifier.align(Alignment.BottomCenter), vm::remoteInput)
                        }
                    }
                    if (!session.allowInput) {
                        Surface(Modifier.align(Alignment.BottomCenter), RoundedCornerShape(24.dp), panel, accent) {
                            Text(stringResource(R.string.remote_view_only), Modifier.padding(14.dp, 7.dp),
                                style = MaterialTheme.typography.labelMedium)
                        }
                    }
                }
            }
        }
    }
}

@Composable private fun DesktopSurface(vm: LanViewModel, session: RemoteControlSession, trackpad: Boolean) {
    val pointer = remember(session.sessionId, session.monitorIndex) { DesktopPointer() }
    BoxWithConstraints(Modifier.fillMaxSize().clipToBounds()) {
        val w = constraints.maxWidth
        val h = constraints.maxHeight
        if (w <= 0 || h <= 0) return@BoxWithConstraints
        val fit = remember(w, h) { RemoteTouchMath.fitRect(w, h, session.streamWidth, session.streamHeight) }
        val currentSession by rememberUpdatedState(session)
        var transform by remember(fit) { mutableStateOf(VideoTransform()) }
        fun visibleTransform() = if (trackpad) RemoteTouchMath.follow(fit, transform, pointer.point) else transform
        // Keep the producer buffer fixed while resizing the view. Only the compositor scales the AVC image.
        AndroidView(factory = { context ->
            SurfaceView(context).apply {
                keepScreenOn = true
                holder.setFixedSize(session.streamWidth, session.streamHeight)
                holder.addCallback(object : SurfaceHolder.Callback {
                    private var display: Closeable? = null
                    override fun surfaceCreated(holder: SurfaceHolder) {
                        val surface = holder.surface
                        val frames = vm.remoteCounters()?.first
                        display = vm.displayRemote(currentSession) {
                            RemoteVideoDecoder(session.streamWidth, session.streamHeight, surface) {
                                frames?.incrementAndGet()
                            }
                        }
                    }
                    override fun surfaceChanged(holder: SurfaceHolder, format: Int, width: Int, height: Int) = Unit
                    override fun surfaceDestroyed(holder: SurfaceHolder) {
                        // Release the codec before we return this Surface.
                        display?.close()
                        display = null
                    }
                })
            }
        }, modifier = Modifier.layout { measurable, _ ->
            val rect = RemoteTouchMath.videoRect(fit, visibleTransform())
            val child = measurable.measure(Constraints.fixed(rect.width.roundToInt().coerceAtLeast(1),
                rect.height.roundToInt().coerceAtLeast(1)))
            layout(w, h) { child.place(rect.left.roundToInt(), rect.top.roundToInt()) }
        })
        Box(Modifier.fillMaxSize().pointerInput(fit, trackpad, session) {
            remoteGestures(fit, trackpad, session.allowInput, pointer, ::visibleTransform, { transform = it }, vm::remoteInput)
        })
        if (trackpad && session.allowInput) Canvas(Modifier.fillMaxSize()) {
            val rect = RemoteTouchMath.videoRect(fit, visibleTransform())
            val center = Offset(rect.left + rect.width * pointer.point.x, rect.top + rect.height * pointer.point.y)
            drawCircle(Color.Black.copy(alpha = .72f), 10.dp.toPx(), center, style = Stroke(3.dp.toPx()))
            drawCircle(accent, 10.dp.toPx(), center, style = Stroke(1.5.dp.toPx()))
            drawCircle(Color.Black, 2.5.dp.toPx(), center)
            drawCircle(Color.White, 1.5.dp.toPx(), center)
        }
    }
}

@Composable private fun FloatingPill(expand: () -> Unit) {
    BoxWithConstraints(Modifier.fillMaxSize()) {
        val side = with(LocalDensity.current) { 48.dp.toPx() }
        val maxX = (constraints.maxWidth - side).coerceAtLeast(0f)
        val maxY = (constraints.maxHeight - side).coerceAtLeast(0f)
        var position by remember(maxX, maxY) { mutableStateOf(Offset(maxX, 0f)) }
        Surface(Modifier.absoluteOffset { IntOffset(position.x.roundToInt(), position.y.roundToInt()) }
            .pointerInput(maxX, maxY) {
                detectDragGestures { change, delta ->
                    change.consume()
                    position = Offset((position.x + delta.x).coerceIn(0f, maxX),
                        (position.y + delta.y).coerceIn(0f, maxY))
                }
            }, RoundedCornerShape(24.dp), panel, accent) {
            GlyphButton(Glyph.Expand, R.string.remote_expand, click = expand)
        }
    }
}

private enum class DesktopMenu { QUALITY, MONITOR, CLIPBOARD }

@Composable private fun RemoteToolbar(
    activity: MainActivity, vm: LanViewModel, gate: AuthGate, session: RemoteControlSession,
    trackpad: Boolean, keyboard: Boolean, shortcuts: Boolean, modifier: Modifier,
    stats: Boolean, toggleStats: () -> Unit,
    toggleMode: () -> Unit, toggleKeyboard: () -> Unit, toggleShortcuts: () -> Unit, collapse: () -> Unit
) {
    val landscape = LocalConfiguration.current.orientation == Configuration.ORIENTATION_LANDSCAPE
    val monitors = vm.state.remoteDesktop?.monitors.orEmpty()
    val quality = vm.state.remoteQuality
    var menu by remember { mutableStateOf<DesktopMenu?>(null) }
    Surface(modifier, RoundedCornerShape(26.dp), panel, Color.White) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            GlyphButton(Glyph.Close, R.string.remote_exit, click = vm::back)
            Row(Modifier.weight(1f, fill = false).horizontalScroll(rememberScrollState()),
                verticalAlignment = Alignment.CenterVertically) {
                if (session.allowAudio) {
                    GlyphButton(if (vm.remoteMuted) Glyph.Muted else Glyph.Sound,
                        if (vm.remoteMuted) R.string.remote_unmute else R.string.mute, click = vm::toggleRemoteMute)
                }
                if (session.allowInput) {
                    TextButton(toggleMode) {
                        Text(stringResource(if (trackpad) R.string.remote_trackpad else R.string.remote_touch))
                    }
                    ToggleGlyph(Glyph.Keyboard, R.string.remote_keyboard, keyboard, toggleKeyboard)
                    ToggleGlyph(Glyph.Hotkeys, R.string.remote_hotkeys, shortcuts, toggleShortcuts)
                }
                Box {
                    GlyphButton(Glyph.Copy, R.string.remote_clipboard, enabled = session.allowClipboard) {
                        menu = DesktopMenu.CLIPBOARD
                    }
                    DropdownMenu(menu == DesktopMenu.CLIPBOARD, { menu = null }) {
                        for (push in listOf(false, true)) {
                            DropdownMenuItem({ Text(stringResource(if (push) R.string.remote_push else R.string.remote_pull)) },
                                onClick = { menu = null; transferClipboard(activity, vm, push) })
                        }
                    }
                }
                TextButton(toggleStats) {
                    Text(stringResource(R.string.remote_diagnostics), color = if (stats) accent else Color.White)
                }
                GlyphButton(Glyph.Rotate, R.string.rotate_screen) {
                    activity.requestedOrientation = if (landscape) ActivityInfo.SCREEN_ORIENTATION_SENSOR_PORTRAIT
                        else ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
                }
                Box {
                    TextButton({ menu = DesktopMenu.QUALITY }) { Text(quality.label()) }
                    DropdownMenu(menu == DesktopMenu.QUALITY, { menu = null }) {
                        RemoteQuality.entries.forEach { preset ->
                            DropdownMenuItem({ Text(preset.label()) }, enabled = quality != preset, onClick = {
                                menu = null
                                vm.startRemoteControl(gate, session.monitorIndex, preset)
                            })
                        }
                    }
                }
                if (monitors.size > 1) Box {
                    GlyphButton(Glyph.Computer, R.string.remote_display) { menu = DesktopMenu.MONITOR }
                    DropdownMenu(menu == DesktopMenu.MONITOR, { menu = null }) {
                        monitors.forEach { monitor ->
                            DropdownMenuItem({ Text(monitor.label()) }, enabled = session.monitorIndex != monitor.index,
                                onClick = {
                                    menu = null
                                    vm.startRemoteControl(gate, monitor.index, quality)
                                })
                        }
                    }
                }
            }
            GlyphButton(Glyph.Collapse, R.string.remote_collapse, click = collapse)
        }
    }
}

@Composable private fun ToggleGlyph(glyph: Glyph, label: Int, active: Boolean, click: () -> Unit) {
    IconToggleButton(active, { click() }) {
        Icon(glyph.image, stringResource(label), tint = if (active) accent else Color.White)
    }
}

private fun transferClipboard(activity: MainActivity, vm: LanViewModel, push: Boolean) {
    val clipboard = activity.getSystemService(ClipboardManager::class.java)
    fun show(label: Int) = Toast.makeText(activity, label, Toast.LENGTH_SHORT).show()
    if (clipboard == null) return show(R.string.remote_clipboard_failed)
    if (push) {
        val text = runCatching { clipboard.primaryClip?.getItemAt(0)?.text?.toString() }.getOrNull()
            ?: return show(R.string.remote_clipboard_failed)
        vm.remoteClipboard(text) { show(if (it != null) R.string.remote_clipboard_sent else R.string.remote_clipboard_failed) }
    } else {
        vm.remoteClipboard(null) { text ->
            if (text == null) show(R.string.remote_clipboard_failed) else runCatching {
                clipboard.setPrimaryClip(ClipData.newPlainText(activity.getString(R.string.remote_clipboard), text))
            }.onFailure { show(R.string.remote_clipboard_failed) }
        }
    }
}

private data class Shortcut(val label: String, val vk: Int, val modifiers: Set<String> = emptySet())

private val shortcuts = listOf(
    Shortcut("Esc", 27), Shortcut("Tab", 9), Shortcut("Ctrl+C", 67, setOf("ctrl")),
    Shortcut("Ctrl+V", 86, setOf("ctrl")), Shortcut("Ctrl+Z", 90, setOf("ctrl")),
    Shortcut("Alt+Tab", 9, setOf("alt")), Shortcut("Del", 46), Shortcut("Enter", 13),
    Shortcut("←", 37), Shortcut("↑", 38), Shortcut("↓", 40), Shortcut("→", 39)
)

@Composable private fun StreamStats(vm: LanViewModel, session: RemoteControlSession, modifier: Modifier) {
    var rates by remember { mutableStateOf("") }
    LaunchedEffect(session.sessionId) {
        val (decoded, received) = vm.remoteCounters() ?: return@LaunchedEffect
        var time = System.nanoTime()
        var frames = decoded.get()
        var bytes = received.get()
        while (true) {
            delay(1000)
            val now = System.nanoTime()
            val seconds = (now - time) / 1e9
            val count = decoded.get()
            val total = received.get()
            rates = "${((count - frames) / seconds).roundToInt()} FPS · ${((total - bytes) / seconds / 1024).roundToInt()} KB/s"
            time = now
            frames = count
            bytes = total
        }
    }
    Surface(modifier, RoundedCornerShape(16.dp), panel, accent) {
        Text("${session.encoder} · ${session.streamWidth}×${session.streamHeight}  $rates",
            Modifier.padding(10.dp, 5.dp), style = MaterialTheme.typography.labelSmall)
    }
}

internal class RemoteDraft {
    var value by mutableStateOf(TextFieldValue())
        private set
    val ready get() = value.composition == null && RemoteInput.Text.allowed(value.text)
    fun edit(next: TextFieldValue) {
        if (next.text.isEmpty() || RemoteInput.Text.allowed(next.text)) value = next
    }
    fun finishComposition() { value = value.copy(composition = null) }
    fun submit(enter: Boolean, send: (RemoteInput) -> Unit) {
        if (!ready) return
        send(RemoteInput.Text(value.text))
        if (enter) send(RemoteInput.Key(13))
        value = TextFieldValue()
    }
}

@Composable private fun RemoteKeys(draft: RemoteDraft, keyboard: Boolean, showStrip: Boolean, modifier: Modifier, send: (RemoteInput) -> Unit) {
    var armed by remember(showStrip) { mutableStateOf(emptySet<String>()) }
    fun tap(vk: Int, modifiers: Set<String> = emptySet()) {
        if (draft.value.text.isNotEmpty() && vk in setOf(8, 13)) return
        RemoteInput.Key.tapOrNull(vk, armed + modifiers)?.let(send)
        armed = emptySet()
    }
    Column(modifier, verticalArrangement = Arrangement.spacedBy(4.dp)) {
        if (keyboard) {
            val focus = remember { FocusRequester() }
            LaunchedEffect(Unit) { focus.requestFocus() }
            Surface(shape = RoundedCornerShape(16.dp), color = panel) {
                Column {
                    TextField(draft.value, draft::edit, Modifier.fillMaxWidth().focusRequester(focus), singleLine = true,
                        placeholder = { Text(stringResource(R.string.remote_type)) },
                        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done))
                    Row(Modifier.horizontalScroll(rememberScrollState())) {
                        TextButton({ tap(8) }, enabled = draft.value.text.isEmpty()) {
                            Text(stringResource(R.string.remote_backspace))
                        }
                        TextButton({ tap(13) }, enabled = draft.value.text.isEmpty()) {
                            Text(stringResource(R.string.remote_enter))
                        }
                        TextButton({ draft.submit(false, send) }, enabled = draft.ready) {
                            Text(stringResource(R.string.remote_send))
                        }
                        TextButton({ draft.submit(true, send) }, enabled = draft.ready) {
                            Text(stringResource(R.string.remote_send_enter))
                        }
                    }
                }
            }
        }
        if (showStrip) {
            Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                listOf("Ctrl", "Alt", "Shift", "Win").forEach { label ->
                    val name = label.lowercase()
                    KeyPill(label, name in armed) { armed = if (name in armed) armed - name else armed + name }
                }
                shortcuts.forEach { key -> KeyPill(key.label, false) { tap(key.vk, key.modifiers) } }
            }
        }
    }
}

@Composable private fun KeyPill(label: String, selected: Boolean, tap: () -> Unit) {
    Surface(onClick = tap, shape = RoundedCornerShape(20.dp), color = if (selected) accent else panel,
        contentColor = if (selected) Color.Black else Color.White) {
        Text(label, Modifier.padding(14.dp, 10.dp), style = MaterialTheme.typography.labelLarge)
    }
}
