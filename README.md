<p align="center">
  <strong>English</strong> · <a href="README_ZH.md">简体中文</a> · <a href="docs/README.md">Docs</a> · <a href="docs/p1/MANUAL-DEVICE-CHECKLIST.md">Device checklist</a> · <a href="docs/p0/SUMMARY.md">P0 results</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/hero-en-dark.svg">
    <img src="docs/assets/readme/hero-en-light.svg" alt="Pane · Watch films from a Windows PC on an Android phone over the local network" width="100%">
  </picture>
</p>

<p align="center">
  <img alt="Pane P1 LAN MVP" src="https://img.shields.io/badge/Pane-P1%20LAN%20MVP-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Windows Go 1.27" src="https://img.shields.io/badge/Windows-Go%201.27-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Android API 28+" src="https://img.shields.io/badge/Android-API%2028%2B-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Player Media3" src="https://img.shields.io/badge/Player-Media3-006b59?style=flat-square&color=006b59&labelColor=172d29">
  <img alt="Protocol v1" src="https://img.shields.io/badge/Protocol-v1-006b59?style=flat-square&color=006b59&labelColor=172d29">
</p>

Share a folder on Windows and browse it from your Android phone. Play the original, switch to a smaller stream or pick up where you stopped. Pane’s first trial is a **local-network debug build**. Two-device acceptance is still pending.

## Quick start

**1 · Build both ends**

Open Windows PowerShell 5.1 in the repository root. The scripts use Go 1.27.5 at `D:\Agent\Tools\go\bin`, FFmpeg and FFprobe 9.1 at `D:\Agent\Tools\ffmpeg\bin`, JDK 17.0.4 at `D:\Program Files\Java\jdk-17.0.4` and the Android SDK at `D:\Android\Sdk` (API 37, Build Tools 36.0.0). The first build needs internet access for dependencies.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1
```

After all six stages pass, install `build/pane-debug.apk` on the phone. The Windows tools and checksum manifest are beside it. For an Android-only build, run the command below and install `android/app/build/outputs/apk/debug/app-debug.apk`.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-android.ps1 testDebugUnitTest lintDebug assembleDebug
```

**2 · Start the PC service**

Connect both devices to the same private LAN. Leave this terminal running.

```powershell
.\build\paned.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'
```

**3 · Share one folder and pair**

Open a second terminal under the same Windows account at the repository root. Replace `D:\Movies` with an existing folder you are comfortable sharing. The example grants browsing, metadata and preview only.

```powershell
.\build\panectl.exe share add movies 'D:\Movies' --browse --stat --preview
.\build\panectl.exe pair --ttl 5m
```

1. Unlock Pane, allow LAN access, tap **Find computers** and select your PC under **Nearby PC**.
2. Tap **Pair a computer** → **Scan QR code**. Scanning fills in the invitation. Tap **Verify invitation** to start the exchange.
3. Compare **all six digits** on both screens. Enter `y` on the PC only if they match. Tap **Connect**, open `movies` and select a video.

If discovery fails, enter the PC’s LAN address and port in **Pairing IP and port** before verifying, or create the invitation with `.\build\panectl.exe pair --lan-hint 192.168.1.10:44772`. Replace the example IP with your PC’s address. The default pairing and business ports are `44772` and `44771` respectively. [Connection guide](android/README.md)

> [!IMPORTANT]
> **Security boundaries**<br>
> Treat the LAN as untrusted. Keep the invitation private. A discovered name grants no access. Incomplete route, VPN, proxy or redirection evidence pauses traffic. Use `panectl devices` and `panectl revoke DEVICE_ID` on the PC to retire a phone.<br>
> On Android 17 (API 37), discovery and manual IP both require `ACCESS_LOCAL_NETWORK`. The system picker grants access only to the selected service.

> [!WARNING]
> Overlapping shares use the strictest permissions. If file identity or recovery is uncertain, the PC refuses the operation. Live recycling is disabled (`recycle_unavailable`). There is no permanent-delete fallback.

<br>

<h3 align="center">Two screens, one six-digit code</h3>

<p align="center">Scan a single-use invite, compare both codes and confirm on the PC. Each pairing has its own secret, protected by Windows DPAPI and Android Keystore.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-security-en-dark.svg">
    <img src="docs/assets/readme/f-security-en-light.svg" alt="Example SAS 530 003, pinned mTLS and the four access checks" width="100%">
  </picture>
</p>

<br>

<h3 align="center">Seek on the original timeline</h3>

<p align="center">Media3 reads the bytes it needs, including the end of the file. The app and system controls use the same position, even when the PC starts a new transcode.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-playback-en-dark.svg">
    <img src="docs/assets/readme/f-playback-en-light.svg" alt="Byte ranges, sequential fMP4 and ready-only HLS at the same source position" width="100%">
  </picture>
</p>

<br>

<h3 align="center">Keep the movie on the PC</h3>

<p align="center">Find the PC by mDNS or enter its LAN address. The PC checks the share and streams directly to Pane over authenticated HTTP/2. The router can stay offline.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme/f-architecture-en-dark.svg">
    <img src="docs/assets/readme/f-architecture-en-light.svg" alt="paned pairs on TCP 44772 and serves Pane on TCP 44771 by default" width="100%">
  </picture>
</p>

## Command reference

Use `.\build\` for the packaged programs. Run the last two commands from `daemon/` with Go on PATH and `CGO_ENABLED=0`.

| Command | Purpose |
| --- | --- |
| `paned` | Run the daemon in the signed-in Windows session. Stop with Ctrl+C. |
| `panectl` | Use `status`, `share list`, `pair`, `devices` and `revoke DEVICE_ID` locally. |
| `scripts/verify-all.ps1` | Audit, test, build, verify the APK and write `build/SHA256SUMS.txt`. |
| `scripts/build-android.ps1` | Run Android unit tests and assemble debug by default. Accepts Gradle task names. |
| `scripts/check-env.ps1 -Json` | Inspect tool versions and availability without changing system settings. |
| `go run ./cmd/pane-agent-probe` | Inspect local Codex and Antigravity CLI capabilities without writing to sessions. |
| `go run ./cmd/pane-bench -duration 5s` | Compare synthetic HTTP/2 and Pion DataChannel traffic on loopback. |

## Documentation

| Topic | Guides and evidence |
| --- | --- |
| Start here | [Index](docs/README.md) · [Windows](daemon/README.md) · [Android](android/README.md) · [Roadmap](TASKS.md) |
| Trial | [P0 gate](docs/p0/SUMMARY.md) · [P1 LAN](docs/p1/07-offline-lan.md) · [Device checklist](docs/p1/MANUAL-DEVICE-CHECKLIST.md) |
| Protocol | [Wire rules and schemas](shared/protocol/README.md) · [Go ↔ Kotlin vectors](shared/vectors/v1-interop.json) |
| Setup and trust | [01 Dependencies](docs/p0/01-build-and-deps.md) · [02 Pairing](docs/p0/02-pairing-and-revocation.md) · [03 Direct paths](docs/p0/03-direct-and-clash.md) |
| Media and files | [04 Concurrency](docs/p0/04-playback-and-concurrency.md) · [05 Transcoding](docs/p0/05-transcode-and-seek.md) · [06 File boundaries](docs/p0/06-file-boundary-and-recycle.md) |
| Desktop and recovery | [07 Agents](docs/p0/07-agent-adapters.md) · [08 Receipts](docs/p0/08-idempotency-and-recovery.md) · [09 Notifications](docs/p0/09-notifications.md) · [10 Power](docs/p0/10-lid-and-login.md) |

## Current status and test coverage

- **Verified locally.** The P0 checks and P1 regression suites cover Windows loopback pairing, browsing, revocation and generated media, plus Android JVM tests for Room, pinned HTTP/2, permission states and playback. Both suites consume the same v1 vectors.
- **Pending on hardware.** The diagrams illustrate the design. Run the [physical checklist](docs/p1/MANUAL-DEVICE-CHECKLIST.md) for an unplugged WAN, Android 17 permissions, camera, biometrics, VPN changes, real 4K/HDR media, PiP and lock-screen controls.
- **Beyond this trial.** Public IPv6/IPv4 WebRTC, live desktop agent control, phone agent alerts and remote desktop remain separate gates. Debug signing is local. This build includes no release APK or Windows installer.
