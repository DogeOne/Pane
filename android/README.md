# Pane for Android

The planned application ID is `dev.pane.app`. T08 introduces Kotlin and Compose, Android Keystore pairing, biometric confirmation, LAN permission handling, direct connectivity checks and Room. T09 adds share browsing and Media3 playback with a random-access DataSource and a shared original timeline for the app and MediaSession.

Use the planned `scripts/build-android.ps1` wrapper to select JDK 17 and the complete Android SDK for the child process. Pin Gradle distribution and checksum, plugins, dependencies and SDK packages as described in the [audit](../docs/p0/01-build-and-deps.md). Target API 37 and cover denial and revocation on Android 17. Keep local SDK overrides and signing material out of Git. The Gradle project and build wrapper arrive in T08.
