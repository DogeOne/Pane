# Pane for Android

Pane (`dev.pane.app`) targets Android 17, API 37, and supports API 28 and later. The Compose Material 3 app starts behind a biometric gate. The LAN trial supports offline QR or manual pairing, authorized directory browsing, original video and server transcoding.

Pane follows the Android system language automatically. It supports Simplified Chinese and English, with English as the default.

## Try the LAN flow

1. Start [paned](../daemon/README.md) and add a share with `--browse --stat --preview`. Run `panectl pair` on the PC. Keep the invitation private.
2. Unlock Pane. On Android 17 grant local network access or choose one computer with the system picker. General discovery and manual entry require broad access. The selected service remains limited to its advertised ports and network.
3. Tap **Pair a computer**. Scan with the optional camera permission or paste the complete `pane://pair?invite=...` link or canonical JSON. Only the camera luminance plane is decoded, locally with ZXing. No Play services or online scanner is needed. A pairing address override takes a numeric LAN address such as `192.168.1.10:44772`. Compare the six-digit 核对码 and approve on the PC only if it matches.
4. Tap **Connect**. The business endpoint defaults to the paired address on port 44771. Select the discovered service or enter a business IP and port for custom listeners. Diagnostics show path status, share count, discovery availability and the last successful directory sync. Use breadcrumbs, pull to refresh or load the next page. Tap a video to play. Permission or network loss stays in Pane.
5. Use the slider, 10-second jumps or a horizontal drag to seek. Drag vertically on the left for brightness or on the right for volume. Toggle system bars and rotation, select 0.5× to 3× playback speed, or choose original, 1080p, 720p or 480p. PiP requires a tap on supported devices. Use the app or media controls for seeking. Background audio continues via the media playback service. Closing the movie or removing the task ends playback.
6. **Revoke** disconnects a local pairing and clears its local records. Use `panectl revoke` separately for PC-side revocation. A closed TLS connection alone cannot distinguish PC revocation from an outage. After PC-side revocation, **Rotate phone identity** affects every paired computer.

## Playback and privacy

- `PaneLanApi` distinguishes raw resources and correlated v1 envelopes. It uses the pinned T08 transport for every operation, including media. Media3 sees only internal URIs. No host path, invitation or grant is used as a player title or notification.
- Media probing uses a separate connection that closes immediately after inspection to release the PC reader. Closing playback normally returns to the live folder. Connection loss or a changed host key clears the folder and its grants until the user reconnects.
- `PaneRangeDataSource` bounds reads to 512 KiB, uses tail reads at EOF and cancels obsolete HTTP/2 streams plus the control-lane request. Version mismatch and cache epoch changes invalidate playback. The service checks for renewal every five seconds, starting a fresh connection and checking the full version after 90 seconds of elapsed time or within 15 seconds of the PC's reported expiry, whichever comes first. This leaves room for clock skew on a two-minute grant. Renewal can cause a short buffering interval.
- `UnifiedTimelinePlayer` wraps ExoPlayer with `ForwardingSimpleBasePlayer`. The app and `MediaSession` share original duration, position and seeks. The service keeps a bounded 24 MiB fMP4 fragment index and replay buffer. In-window seeks reuse available data. A rewind still needs the next sequential pull, since canceling that pull ends the daemon session. A cross-window seek or quality change cancels obsolete work, stops the old session and starts at the captured original timestamp.
- Sequential fMP4 starts with its own init fragment. The session-scoped HLS fallback converts only generated, ready segments into a local manifest. No entries are predicted from probe duration. Unsupported original decoders can fall back to 720p. The PC must have a working media probe.
- Resume uses the PC position and falls back to matching Room progress. Completion or a changed source resets the playhead. Checkpoints run every five seconds and on pause, background and stop. Local persistence precedes the PC PUT.

## Build on Windows

Run in Windows PowerShell from the repository root.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/test-build-android.ps1
```

To update dependency records after reviewing a catalog change, run the following with network access. Keep any required proxy settings local to that process. Check the lock and checksum diff, then repeat the normal build without the metadata-writing flags.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug --write-locks --write-verification-metadata sha256
```

The default tasks are `testDebugUnitTest assembleDebug`. Other arguments go directly to the checked-in Gradle wrapper after `--no-daemon`. A first build needs HTTPS access to Gradle distributions, Google Maven and Maven Central. An already populated cache supports `--offline`. Configure any required development proxy in the invoking process only.

| Verified input | Value |
| --- | --- |
| Oracle JDK | 17.0.4 at `D:\Program Files\Java\jdk-17.0.4` |
| Android SDK | `D:\Android\Sdk` with `platforms\android-37.0` revision 2, build tools 36.0.0 and platform tools |
| Gradle and Android Gradle Plugin | 9.6.0 and 9.2.1 |
| Built-in Kotlin and Compose compiler | 2.2.10, KSP 2.3.9 |
| Material 3, Room, Biometric | 1.4.0, 2.8.4, 1.1.0 |
| Media3, CameraX, ZXing Core | 1.9.3, 1.5.3, 3.5.4 |
| OkHttp and Bouncy Castle | 5.3.2 and 1.87 |

The script selects Java and both Android SDK environment variables for the process and restores the caller's environment. It isolates Gradle and Android user state under ignored `android/.gradle/`. To use a dedicated scratch directory, set `TEMP` and `TMP` in the parent process. The script passes the location as `java.io.tmpdir`. Keep local paths, debug keys and release signing material out of Git. Update the local JDK to a supported patch level before a release build.

The debug APK is `android/app/build/outputs/apk/debug/app-debug.apk`. JUnit XML is under `android/app/build/test-results/testDebugUnitTest/` and lint reports under `android/app/build/reports/`. The version catalog, wrapper distribution SHA-256, Gradle locks, dependency verification metadata and Room schema are checked in. The wrapper JAR SHA-256 is `497c8c2a7e5031f6aa847f88104aa80a93532ec32ee17bdb8d1d2f67a194a9c7`. Review changed dependencies and their upstream checksums before accepting regenerated locks or verification metadata. The recorded artifact set covers the Windows debug build and tests.

## Integration boundaries

- **Authentication.** `AuthGate` uses elapsed time, starts locked and defaults to a 30-second background timeout. Strong biometrics are the default. A configured app-open policy can include device credentials on API 30+. On older releases that policy remains biometric-only. Delete, approval, remote control and lowering protection always require a fresh strong prompt. A token permits one matching target and digest for 15 seconds. Backgrounding invalidates pending operations.
- **Identity.** Open the process-wide `PaneRepository` on an IO dispatcher. The Android Keystore AES-256-GCM key wraps an Ed25519 PKCS#8 private key and independent per-host secrets. Hardware backing depends on device support. The alias, purpose and identities are authenticated and a host seal also binds its full pin. Room stores ciphertext for secrets. Display names, local hints, favorites, cursors and progress remain ordinary private app data. Treat loss of the wrapping key or an invalid seal as an error.
- **Pairing.** Feed a strictly decoded QR invite and the verified pairing endpoint to `PairingClient`. Display the SAS during the PC confirmation wait. Only the matching live exchange can save the pairing. A1 channels use the [v1 transcript and channel rules](../docs/p0/02-pairing-and-revocation.md#v1-interoperability-decisions). Use `acceptsChannel` for live resolution. A channel gives no authorization.
- **Local network.** Both manual entry and general discovery require broad access on API 37+. The picker grants access to one service's address and advertised ports on the selected network. A separate NSD subscription watches that service after the picker unregisters. Loss of the service, network or subscription clears the grant. If the original address, ports, identity hints or network no longer match, select the computer again. Discovery metadata is untrusted. Keep an `AndroidPathMonitor` open for each numeric endpoint. An active Wi-Fi or Ethernet interface, matching address and on-link route, a valid grant and independent negative proxy, VPN and redirection checks are all required. A change cancels active sends before rechecking. Ambiguous routes, private DNS and incomplete observations pause traffic. The monitor has no VPN service or bypass switch.
- **Transport.** Use `BusinessClient.connect` with the paired host ID, its monitor's guard and a callback to invalidate media on an epoch change. Use one client per session and close it before closing the monitor. BCJSSE provides Ed25519 mutual TLS. The complete leaf SPKI SHA-256 is the trust anchor. OkHttp requires HTTP/1.1 in its HTTPS protocol list, so a network interceptor rejects anything except negotiated HTTP/2 with TLS 1.3 and a client certificate before writing a request. The transport checks socket endpoints and path generation, disables proxies, redirects and retries, and limits decoded JSON bodies. Check `Reply.status` even when `body` is null. Empty and non-JSON HTTP errors retain the status and headers. Callers of business routes supply and validate the [operation-specific v1 payloads](../shared/protocol/README.md).
- **Cleanup.** `revoke` closes tracked clients, erases the stored pairing seal, invalidates channel lookups and clears host favorites, positions and cursors. A new pairing exchange is required. `removeShare` removes that share's positions and favorites and resets the host sync cursor. The local operation ledger preserves original bindings through expiry. Only a first reservation is actionable. Reconcile uncertain effects with the PC.
- **Re-pairing after PC revocation.** The daemon permanently retires the old phone ID and public key. Call `PaneRepository.rotateIdentity()` on an IO dispatcher before starting a fresh QR exchange. Rotation changes the phone ID and Ed25519 key for **every host**, closes pairing and business clients, invalidates pending confirmations, and clears local bindings, favorites, positions and cursors. Pair each computer again. Rotation has no effect on remote grant records, so revoke the old phone on other computers separately.

## Validation limits

The T09 JVM tests cover request encoding and cancellation over pinned HTTP/2, range read races, EOF bounds, stale versions, grant renewal under clock skew, original-time forwarding and seek decisions, ready-only HLS, dual-store progress, pairing and browser state. They use a test AES key, Robolectric API 35 with in-memory and file-backed Room, and an HTTP/2 loopback server with real Ed25519 certificates. The first-launch test sets the reported SDK to 37 during ViewModel creation and processes a denied permission while Room startup is pending. Service tests exercise connection loss, a changed host certificate, normal close and probe socket teardown. A fake NSD registry models Android 17 picker unregistration and service loss. Robolectric uses the JDK's crypto provider for JAR verification. Lint may flag the dedicated pinning trust manager, bundled provider classes and newer dependency versions.

Physical Android 17 validation still needs a device and Windows host. Test Keystore persistence and hardware backing, real prompt cancellation and background locking, Nearby devices denial and revocation, NSD and scoped picker loss, manual LAN access, Wi-Fi and VPN changes, private DNS and proxy/PAC handling. Confirm pairing and revocation against `paned` with WAN disconnected, including both ports and the PC's independent route checks. Exercise real camera scanning, the system picker before its first update, SAS denial and expiry, rapid seeks including tail-indexed MP4, playback across grant renewal, hardware decode, fMP4 and HLS transitions, background audio, Bluetooth, notification controls, lock/unlock, rotation and PiP on hardware. The JVM tests do not establish physical-device or two-device interoperability.
