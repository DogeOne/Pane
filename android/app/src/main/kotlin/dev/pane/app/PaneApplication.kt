package dev.pane.app

import android.app.Application
import dev.pane.app.ui.TemporaryOpens

class PaneApplication : Application() {
    override fun onCreate() {
        super.onCreate()
        TemporaryOpens(this).clear()
    }
}
