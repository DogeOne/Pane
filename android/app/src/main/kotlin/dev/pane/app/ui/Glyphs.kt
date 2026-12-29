package dev.pane.app.ui

import androidx.annotation.StringRes
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.PathParser
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp

/** Small 24-unit vectors shared by the browser and the fullscreen controls. */
internal enum class Glyph(path: String, solid: Boolean = false) {
    Search("M18 10 A8 8 0 1 1 2 10 A8 8 0 1 1 18 10 M16 16 L22 22"),
    Add("M12 4 V20 M4 12 H20"),
    Computer("M4 4 H20 Q22 4 22 6 V15 Q22 17 20 17 H4 Q2 17 2 15 V6 Q2 4 4 4 Z M12 17 V21 M8 21 H16"),
    Settings("M10 2 H14 L14.6 4.6 L17 6 L19.6 5.2 L21.6 8.8 L19.6 10.6 V13.4 L21.6 15.2 " +
        "L19.6 18.8 L17 18 L14.6 19.4 L14 22 H10 L9.4 19.4 L7 18 L4.4 18.8 L2.4 15.2 L4.4 13.4 V10.6 " +
        "L2.4 8.8 L4.4 5.2 L7 6 L9.4 4.6 Z M15.4 12 A3.4 3.4 0 1 1 8.6 12 A3.4 3.4 0 1 1 15.4 12"),
    MoreVertical("M12 5 V5.6 M12 11.7 V12.3 M12 18.4 V19"),
    Expand("M6 9 L12 15 L18 9"),
    Collapse("M6 15 L12 9 L18 15"),
    Keyboard("M2 5 H22 V19 H2 Z M6 9 H6.1 M10 9 H10.1 M14 9 H14.1 M18 9 H18.1 " +
        "M6 12 H6.1 M10 12 H10.1 M14 12 H14.1 M18 12 H18.1 M8 15 H16"),
    Hotkeys("M8 8 H5 A3 3 0 1 1 8 5 V19 A3 3 0 1 1 5 16 H19 A3 3 0 1 1 16 19 V5 A3 3 0 1 1 19 8 Z"),
    Stop("M5 5 H19 V19 H5 Z", true),
    Terminal("M3 5 L10 12 L3 19 M12 19 H21"),
    More("M5 12 H5.5 M11.75 12 H12.25 M18.5 12 H19"),
    Close("M6 6 L18 18 M18 6 L6 18"),
    Star("M12 2 L15 9 L22 9 L16.5 14 L18.5 21 L12 17 L5.5 21 L7.5 14 L2 9 L9 9 Z", true),
    Download("M12 3 V16 M6 10 L12 16 L18 10 M3 17 V21 H21 V17"),
    Rename("M4 16 L16 4 L20 8 L8 20 L3 21 Z M13 7 L17 11"),
    Copy("M5 16 H3 V3 H16 V5 M8 8 H21 V21 H8 Z"),
    Info("M22 12 A10 10 0 1 1 2 12 A10 10 0 1 1 22 12 M12 11 V17 M12 7 V7.3"),
    CenteredTimeline("M12 3 V21 M3 8 V16 M7 10 V14 M17 10 V14 M21 8 V16"),
    FullBar("M2 12 H6 M12 12 H22 M12 12 A3 3 0 1 1 6 12 A3 3 0 1 1 12 12"),
    Move("M4 6 V4 H20 V20 H4 V18 M2 12 H15 M10 7 L15 12 L10 17"),
    Trash("M3 6 H21 M9 3 H15 M5 6 L6 21 H18 L19 6 M10 10 V17 M14 10 V17"),
    Folder("M2 6 Q2 4 4 4 H9 L12 7 H20 Q22 7 22 9 V18 Q22 20 20 20 H4 Q2 20 2 18 Z M2 10 H22"),
    Picture("M5 3 H19 Q21 3 21 5 V19 Q21 21 19 21 H5 Q3 21 3 19 V5 Q3 3 5 3 Z M3 17 L9 11 L14 16 L17 13 L21 17 M16 8 H16.3"),
    Video("M5 4 H19 Q22 4 22 7 V17 Q22 20 19 20 H5 Q2 20 2 17 V7 Q2 4 5 4 Z M10 9 L15 12 L10 15 Z"),
    File("M6 2 H14 L20 8 V20 Q20 22 18 22 H6 Q4 22 4 20 V4 Q4 2 6 2 Z M14 2 V8 H20 M8 13 H16 M8 17 H13"),
    Grid("M3 3 H10 V10 H3 Z M14 3 H21 V10 H14 Z M3 14 H10 V21 H3 Z M14 14 H21 V21 H14 Z"),
    List("M3 5 H5 M9 5 H21 M3 12 H5 M9 12 H21 M3 19 H5 M9 19 H21"),
    Up("M6 10 L12 4 L18 10 M12 4 V20"),
    Down("M6 14 L12 20 L18 14 M12 20 V4"),
    Check("M4 12 L10 18 L20 6"),
    Back("M20 12 H4 M11 5 L4 12 L11 19"),
    Previous("M15 5 L8 12 L15 19"),
    Next("M9 5 L16 12 L9 19"),
    Play("M6 4 Q6 2 8 3 L21 11 Q22 12 21 13 L8 21 Q6 22 6 20 Z", true),
    Pause("M5 4 H10 V20 H5 Z M14 4 H19 V20 H14 Z", true),
    Timer("M21 13 A9 9 0 1 1 3 13 A9 9 0 1 1 21 13 M12 8 V13 L15 15 M10 1 H14"),
    Rotate("M4 7 V2 M4 7 H9 M4 7 A9 9 0 0 1 21 11 M20 17 V22 M20 17 H15 M20 17 A9 9 0 0 1 3 13"),
    Pip("M3 4 H21 V20 H3 Z M12 11 H18 V17 H12 Z"),
    Lock("M5 10 H19 V21 H5 Z M8 10 V7 A4 4 0 0 1 16 7 V10 M12 15 V17"),
    Unlock("M5 10 H19 V21 H5 Z M8 10 V7 A4 4 0 0 1 16 7 M12 15 V17"),
    Sound("M2 9 H6 L11 5 V19 L6 15 H2 Z M15 9 Q18 12 15 15 M18 5 Q25 12 18 19"),
    Muted("M2 9 H6 L11 5 V19 L6 15 H2 Z M16 9 L22 15 M16 15 L22 9"),
    Rewind("M9 2 L5 6 L10 8 M5 6 A9 9 0 1 1 3 13"),
    Forward("M15 2 L19 6 L14 8 M19 6 A9 9 0 1 0 21 13");

    val image = ImageVector.Builder(name, 24.dp, 24.dp, 24f, 24f).apply {
        val ink = SolidColor(Color.Black)
        addPath(PathParser().parsePathString(path).toNodes(), fill = if (solid) ink else null,
            stroke = if (solid) null else ink, strokeLineWidth = 1.9f,
            strokeLineCap = StrokeCap.Round, strokeLineJoin = StrokeJoin.Round)
    }.build()
}

@Composable internal fun GlyphButton(
    glyph: Glyph, @StringRes label: Int, modifier: Modifier = Modifier, enabled: Boolean = true, click: () -> Unit
) {
    IconButton(click, modifier, enabled = enabled) { Icon(glyph.image, stringResource(label)) }
}
