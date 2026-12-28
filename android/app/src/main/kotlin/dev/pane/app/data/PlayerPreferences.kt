package dev.pane.app.data

import android.content.Context
import androidx.core.content.edit

internal enum class ScrubberMode { FULL_BAR, CENTERED_SCROLL }

internal class PlayerPreferences(context: Context) {
    private val prefs = context.getSharedPreferences("player", Context.MODE_PRIVATE)

    var scrubberMode: ScrubberMode
        get() {
            val saved = prefs.getString("scrubber_mode", null)
            return ScrubberMode.entries.firstOrNull { it.name == saved } ?: ScrubberMode.FULL_BAR
        }
        set(value) = prefs.edit { putString("scrubber_mode", value.name) }
}
