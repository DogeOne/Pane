package dev.pane.app.data

import android.content.Context
import androidx.core.content.edit

internal enum class Framing { FIT, ZOOM, FILL }
internal enum class CaptionSize(val sp: Int) { SMALL(15), MEDIUM(19), LARGE(24) }

internal enum class ScrubberMode { FULL_BAR, CENTERED_SCROLL }

internal class PlayerPreferences(context: Context) {
    private val prefs = context.getSharedPreferences("player", Context.MODE_PRIVATE)

    var framing: Framing
        get() = Framing.entries.find { it.name == prefs.getString("framing", null) } ?: Framing.FIT
        set(value) = prefs.edit { putString("framing", value.name) }

    var captionSize: CaptionSize
        get() = CaptionSize.entries.find { it.name == prefs.getString("caption_size", null) } ?: CaptionSize.MEDIUM
        set(value) = prefs.edit { putString("caption_size", value.name) }

    var captionBackground: Boolean
        get() = prefs.getBoolean("caption_background", true)
        set(value) = prefs.edit { putBoolean("caption_background", value) }

    var scrubberMode: ScrubberMode
        get() {
            val saved = prefs.getString("scrubber_mode", null)
            return ScrubberMode.entries.firstOrNull { it.name == saved } ?: ScrubberMode.FULL_BAR
        }
        set(value) = prefs.edit { putString("scrubber_mode", value.name) }
}
