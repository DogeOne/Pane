# Pane for Android

Pane (`dev.pane.app`) targets Android 17, API 37, and supports installation from API 28. The Compose Material 3 shell opens locked. After verification it offers local network permission, NSD discovery, the Android 17 system picker and a manual IP route check. These actions report only local path status. QR scanning, browsing and Media3 playback UI belong to T09.

## Build on Windows

Run in Windows PowerShell from the repository root.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/test-build-android.ps1
```

The default tasks are `testDebugUnitTest assembleDebug`. Other arguments go directly to the checked-in Gradle wrapper after `--no-daemon`. A first build needs HTTPS access to Gradle distributions, Google Maven and Maven Central. An already populated cache supports `--offline`. Configure any required development proxy in the invoking process only.

| Verified input | Value |
| --- | --- |
| Oracle JDK | 17.0.4 at `D:\Program Files\Java\jdk-17.0.4` |
| Android SDK | `D:\Android\Sdk` with `platforms\android-37.0` revision 2, build tools 36.0.0 and platform tools |
| Gradle and Android Gradle Plugin | 9.6.0 and 9.2.1 |
| Built-in Kotlin and Compose compiler | 2.2.10, KSP 2.3.9 |
| Material 3, Room, Biometric | 1.4.0, 2.8.4, 1.1.0 |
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

JVM tests use a test AES key, Robolectric API 35 with file-backed Room, and an HTTP/2 loopback server with real Ed25519 certificates. JVM tests model Android 17 picker unregistration and service loss using a fake NSD registry. They also exercise the local network permission and route state machines. Robolectric uses the JDK's crypto provider for JAR verification. Lint may flag the dedicated pinning trust manager, bundled provider classes and newer dependency versions.

Physical Android 17 validation still needs a device and Windows host. Test Keystore persistence and hardware backing, real prompt cancellation and background locking, Nearby devices denial and revocation, NSD and scoped picker loss, manual LAN access, Wi-Fi and VPN changes, private DNS and proxy/PAC handling. Confirm pairing and revocation against `paned` with WAN disconnected, including both ports and the PC's independent route checks. The JVM tests do not establish physical-device or two-device interoperability.
